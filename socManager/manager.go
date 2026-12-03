package socManager

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

var (
	ErrClientSendBufferFull = errors.New("websocket client send buffer full")
	ErrClientClosed         = errors.New("websocket client closed")

	verboseLogsFlag atomic.Bool
)

func init() {
	SetVerboseLogging(strings.EqualFold(strings.TrimSpace(os.Getenv("VERBOSE_LOGS")), "true"))
}

func SetVerboseLogging(enabled bool) {
	verboseLogsFlag.Store(enabled)
}

type wsOutbound struct {
	prepared *websocket.PreparedMessage
	raw      []byte
}

type ClientStudentInfo struct {
	ID       uint   `json:"id"`
	Email    string `json:"email"`
	FullName string `json:"full_name"`
	UserType string `json:"user_type"`
}

type Client struct {
	Conn      *websocket.Conn
	UserID    uint
	UserType  string
	Email     string
	FullName  string
	IsHost    bool
	writeMu   sync.Mutex
	send      chan wsOutbound
	closeMu   sync.RWMutex
	closed    bool
	closeOnce sync.Once
}

func (c *Client) StartWritePump() {
	bufCap := 64
	if c.IsHost {
		bufCap = 4096
	}
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return
	}
	if c.send == nil {
		c.send = make(chan wsOutbound, bufCap)
	}
	sendCh := c.send
	c.closeMu.Unlock()

	go func() {
		defer func() {
			if c.Conn != nil {
				_ = c.Conn.Close()
			}
		}()
		for msg := range sendCh {
			if c.Conn == nil {
				continue
			}
			_ = c.Conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			var err error
			if msg.prepared != nil {
				err = c.Conn.WritePreparedMessage(msg.prepared)
			} else {
				err = c.Conn.WriteMessage(websocket.TextMessage, msg.raw)
			}
			if err != nil {
				return
			}
		}
		if c.Conn != nil {
			_ = c.Conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			_ = c.Conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		}
	}()
}

func (c *Client) enqueue(out wsOutbound) (error, bool) {
	c.closeMu.RLock()
	defer c.closeMu.RUnlock()
	if c.closed {
		return ErrClientClosed, true
	}
	if c.send == nil {
		return nil, false
	}
	select {
	case c.send <- out:
		return nil, true
	default:
		return ErrClientSendBufferFull, true
	}
}

func (c *Client) EnqueuePrepared(pm *websocket.PreparedMessage) error {
	if pm == nil {
		return errors.New("nil prepared message")
	}
	if err, handled := c.enqueue(wsOutbound{prepared: pm}); handled {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.Conn == nil {
		return errors.New("nil websocket connection")
	}
	return c.Conn.WritePreparedMessage(pm)
}

func (c *Client) WriteJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if qErr, handled := c.enqueue(wsOutbound{raw: raw}); handled {
		return qErr
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.Conn == nil {
		return errors.New("nil websocket connection")
	}
	return c.Conn.WriteMessage(websocket.TextMessage, raw)
}

func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.closeMu.Lock()
		c.closed = true
		sendCh := c.send
		c.closeMu.Unlock()

		if sendCh != nil {
			close(sendCh)
		} else if c.Conn != nil {
			c.writeMu.Lock()
			_ = c.Conn.Close()
			c.writeMu.Unlock()
		}
	})
	return nil
}

type Room struct {
	ID                 string
	QuizEventID        uint
	TeacherID          uint
	EventStartTime     int64
	EventEndTime       int64
	PausedAtMs         int64
	RemainingMs        int64
	TotalPausedMs      int64
	PauseReason        string
	CurrentQuestionIdx int
	StartQuiz          atomic.Bool
	Paused             atomic.Bool
	Ended              atomic.Bool
	Dirty              atomic.Bool
	hostCount          atomic.Int32
	lastHostFeedNs     atomic.Int64
	Clients            map[uint]*Client
	Participants       map[uint]bool
	Kicked             map[uint]bool
	Submitted          map[uint]bool
	Violations         map[uint]int
	autoEndTimer       *time.Timer
	mu                 sync.RWMutex
}

type RoomPersistentState struct {
	StartQuiz          bool         `json:"start_quiz"`
	Paused             bool         `json:"paused"`
	EventStartTime     int64        `json:"event_start_time"`
	EventEndTime       int64        `json:"event_end_time"`
	PausedAtMs         int64        `json:"paused_at_ms"`
	RemainingMs        int64        `json:"remaining_ms"`
	TotalPausedMs      int64        `json:"total_paused_ms"`
	PauseReason        string       `json:"pause_reason,omitempty"`
	CurrentQuestionIdx int          `json:"current_question_idx"`
	Participants       []uint       `json:"participants,omitempty"`
	Kicked             []uint       `json:"kicked,omitempty"`
	Submitted          []uint       `json:"submitted,omitempty"`
	Violations         map[uint]int `json:"violations,omitempty"`
}

type RoomSnapshot struct {
	ChannelCode      string `json:"channel_code"`
	QuizEventID      uint   `json:"quiz_event_id"`
	TeacherID        uint   `json:"teacher_id"`
	Started          bool   `json:"started"`
	Paused           bool   `json:"paused"`
	Ended            bool   `json:"ended"`
	PauseReason      string `json:"pause_reason,omitempty"`
	RemainingMs      int64  `json:"remaining_ms"`
	StartTime        int64  `json:"start_time"`
	EndTime          int64  `json:"end_time"`
	ConnectedStudents int   `json:"connected_students"`
	ConnectedHosts   int    `json:"connected_hosts"`
	ParticipantCount int    `json:"participant_count"`
}

const numManagerShards = 64

type managerShard struct {
	mu    sync.RWMutex
	rooms map[string]*Room
}

type Manager struct {
	shards          [numManagerShards]managerShard
	beforeResetHook func()
	hookMu          sync.RWMutex
}

func newManager() *Manager {
	m := &Manager{}
	for i := 0; i < numManagerShards; i++ {
		m.shards[i].rooms = make(map[string]*Room)
	}
	return m
}

var manager = newManager()

func GetManager() *Manager {
	return manager
}

func fnv64aManager(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func (m *Manager) shardFor(channelCode string) *managerShard {
	return &m.shards[fnv64aManager(channelCode)&(numManagerShards-1)]
}

func (m *Manager) SetBeforeResetHook(fn func()) {
	m.hookMu.Lock()
	m.beforeResetHook = fn
	m.hookMu.Unlock()
}

func (m *Manager) CreateRoom(quizEventID uint, channelCode string, teacherID uint) *Room {
	if verboseLogsFlag.Load() {
		log.Printf("Creating room - quizEventID: %d | channel_code: %s | teacherID: %d", quizEventID, channelCode, teacherID)
	}
	room := &Room{
		ID:           channelCode,
		QuizEventID:  quizEventID,
		TeacherID:    teacherID,
		Clients:      make(map[uint]*Client),
		Participants: make(map[uint]bool),
		Kicked:       make(map[uint]bool),
		Submitted:    make(map[uint]bool),
		Violations:   make(map[uint]int),
	}

	sh := m.shardFor(channelCode)
	sh.mu.Lock()
	old, exists := sh.rooms[channelCode]
	sh.rooms[channelCode] = room
	sh.mu.Unlock()

	if exists && old != nil {
		old.CloseRoom()
	}

	return room
}

func (m *Manager) RestoreRoomFromState(quizEventID uint, channelCode string, teacherID uint, state RoomPersistentState) *Room {
	room := m.CreateRoom(quizEventID, channelCode, teacherID)
	room.mu.Lock()
	defer room.mu.Unlock()

	room.StartQuiz.Store(state.StartQuiz)
	room.Paused.Store(state.Paused)
	room.EventStartTime = state.EventStartTime
	room.EventEndTime = state.EventEndTime
	room.PausedAtMs = state.PausedAtMs
	room.RemainingMs = state.RemainingMs
	room.TotalPausedMs = state.TotalPausedMs
	room.PauseReason = state.PauseReason
	room.CurrentQuestionIdx = state.CurrentQuestionIdx

	for _, uid := range state.Participants {
		room.Participants[uid] = true
	}
	for _, uid := range state.Kicked {
		room.Kicked[uid] = true
		delete(room.Participants, uid)
	}
	for _, uid := range state.Submitted {
		room.Submitted[uid] = true
	}
	for uid, cnt := range state.Violations {
		room.Violations[uid] = cnt
	}
	return room
}

func (m *Manager) GetRoom(channelCode string) (*Room, bool) {
	sh := m.shardFor(channelCode)
	sh.mu.RLock()
	room, exists := sh.rooms[channelCode]
	sh.mu.RUnlock()
	return room, exists
}

func (m *Manager) DeleteRoom(channelCode string) {
	sh := m.shardFor(channelCode)
	sh.mu.Lock()
	room, exists := sh.rooms[channelCode]
	if exists {
		delete(sh.rooms, channelCode)
	}
	sh.mu.Unlock()
	if exists && room != nil {
		room.CloseRoom()
	}
}

func (m *Manager) Reset() {
	m.hookMu.RLock()
	hook := m.beforeResetHook
	m.hookMu.RUnlock()
	if hook != nil {
		hook()
	}

	var rooms []*Room
	for i := 0; i < numManagerShards; i++ {
		sh := &m.shards[i]
		sh.mu.Lock()
		for _, r := range sh.rooms {
			if r != nil {
				rooms = append(rooms, r)
			}
		}
		sh.rooms = make(map[string]*Room)
		sh.mu.Unlock()
	}

	for _, r := range rooms {
		r.CloseRoom()
	}
}

func (m *Manager) GetAllRoomsSnapshot() []RoomSnapshot {
	rooms := make([]*Room, 0)
	for i := 0; i < numManagerShards; i++ {
		sh := &m.shards[i]
		sh.mu.RLock()
		for _, r := range sh.rooms {
			if r != nil {
				rooms = append(rooms, r)
			}
		}
		sh.mu.RUnlock()
	}

	snapshots := make([]RoomSnapshot, 0, len(rooms))
	for _, r := range rooms {
		r.mu.RLock()
		students := 0
		hosts := 0
		for uid, c := range r.Clients {
			if c == nil {
				continue
			}
			if c.IsHost || uid == r.TeacherID {
				hosts++
			} else {
				students++
			}
		}
		remMs := r.RemainingMs
		if !r.Paused.Load() && r.StartQuiz.Load() && !r.Ended.Load() && r.EventEndTime > 0 {
			rem := r.EventEndTime - time.Now().UnixMilli()
			if rem < 0 {
				rem = 0
			}
			remMs = rem
		}
		snapshots = append(snapshots, RoomSnapshot{
			ChannelCode:       r.ID,
			QuizEventID:       r.QuizEventID,
			TeacherID:         r.TeacherID,
			Started:           r.StartQuiz.Load(),
			Paused:            r.Paused.Load(),
			Ended:             r.Ended.Load(),
			PauseReason:       r.PauseReason,
			RemainingMs:       remMs,
			StartTime:         r.EventStartTime,
			EndTime:           r.EventEndTime,
			ConnectedStudents: students,
			ConnectedHosts:    hosts,
			ParticipantCount:  len(r.Participants),
		})
		r.mu.RUnlock()
	}
	return snapshots
}

func (r *Room) AddParticipant(userID uint) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Kicked[userID] {
		return false
	}
	r.Participants[userID] = true
	return true
}

func (r *Room) IsParticipant(userID uint) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Participants[userID]
}

func (r *Room) IsKicked(userID uint) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Kicked[userID]
}

func (r *Room) GetParticipantIDs() []uint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]uint, 0, len(r.Participants))
	for uid, ok := range r.Participants {
		if ok && !r.Kicked[uid] {
			ids = append(ids, uid)
		}
	}
	return ids
}

func (r *Room) GetConnectedStudentIDs() []uint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]uint, 0, len(r.Clients))
	for uid, c := range r.Clients {
		if c != nil && !c.IsHost && uid != r.TeacherID {
			ids = append(ids, uid)
		}
	}
	return ids
}

func isRoomHostClient(c *Client, teacherID uint) bool {
	return c != nil && (c.IsHost || c.UserID == teacherID)
}

func (r *Room) GetConnectedStudentsInfo() []ClientStudentInfo {
	infos, _ := r.GetConnectedStudentsInfoLimited(0)
	return infos
}

func (r *Room) GetConnectedStudentsInfoLimited(limit int) ([]ClientStudentInfo, int) {
	r.mu.RLock()
	capHint := len(r.Clients)
	if limit > 0 && capHint > limit {
		capHint = limit
	}
	out := make([]ClientStudentInfo, 0, capHint)
	total := 0
	for uid, c := range r.Clients {
		if c != nil && !c.IsHost && uid != r.TeacherID {
			total++
			if limit <= 0 || len(out) < limit {
				fullName := c.FullName
				if fullName == "" {
					fullName = c.Email
				}
				out = append(out, ClientStudentInfo{
					ID:       uid,
					Email:    c.Email,
					FullName: fullName,
					UserType: c.UserType,
				})
			}
		}
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, total
}

func (r *Room) ConnectedClientCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.Clients)
}

func (r *Room) HasConnectedHosts() bool {
	return r.hostCount.Load() > 0
}

func (r *Room) AllowHostFeedUpdate(maxPerSec int64) bool {
	if maxPerSec <= 0 || r.ConnectedClientCount() <= 500 {
		return true
	}
	minStep := int64(time.Second) / maxPerSec
	now := time.Now().UnixNano()
	prev := r.lastHostFeedNs.Load()
	if now-prev < minStep {
		return false
	}
	return r.lastHostFeedNs.CompareAndSwap(prev, now)
}

func (r *Room) RegisterClient(client *Client) {
	r.mu.Lock()
	old := r.Clients[client.UserID]
	r.Clients[client.UserID] = client
	if old != nil && old != client && isRoomHostClient(old, r.TeacherID) {
		r.hostCount.Add(-1)
	}
	if old != client && isRoomHostClient(client, r.TeacherID) {
		r.hostCount.Add(1)
	}
	r.mu.Unlock()

	if old != nil && old != client {
		_ = old.Close()
	}
	if verboseLogsFlag.Load() {
		log.Printf("Client %d (%s) joined room %s", client.UserID, client.UserType, r.ID)
	}
}

func (r *Room) UnregisterClient(userID uint, client *Client) {
	r.mu.Lock()
	removed := false
	var removedClient *Client
	if cur, ok := r.Clients[userID]; ok && (client == nil || cur == client) {
		removedClient = cur
		delete(r.Clients, userID)
		removed = true
		if isRoomHostClient(cur, r.TeacherID) {
			r.hostCount.Add(-1)
		}
	}
	r.mu.Unlock()

	if client != nil {
		_ = client.Close()
	} else if removedClient != nil {
		_ = removedClient.Close()
	}
	if removed && verboseLogsFlag.Load() {
		log.Printf("Client %d left room %s", userID, r.ID)
	}
}

func (r *Room) SetTimeBounds(startMs, endMs int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.EventStartTime = startMs
	r.EventEndTime = endMs
}

func (r *Room) GetTimeBounds() (int64, int64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.EventStartTime, r.EventEndTime
}

func (r *Room) SetAutoEndTimer(d time.Duration, fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.autoEndTimer != nil {
		r.autoEndTimer.Stop()
		r.autoEndTimer = nil
	}
	if d > 0 {
		r.autoEndTimer = time.AfterFunc(d, fn)
	}
}

func (r *Room) CancelAutoEndTimer() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.autoEndTimer != nil {
		r.autoEndTimer.Stop()
		r.autoEndTimer = nil
	}
}

func (r *Room) Pause(reason string) (remainingMs int64, pausedAtMs int64, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.StartQuiz.Load() || r.Ended.Load() || !r.Paused.CompareAndSwap(false, true) {
		return 0, 0, false
	}
	if r.autoEndTimer != nil {
		r.autoEndTimer.Stop()
		r.autoEndTimer = nil
	}
	nowMs := time.Now().UnixMilli()
	rem := r.EventEndTime - nowMs
	if rem < 0 {
		rem = 0
	}
	r.PausedAtMs = nowMs
	r.RemainingMs = rem
	r.PauseReason = strings.TrimSpace(reason)
	return rem, nowMs, true
}

func (r *Room) Resume() (newEndMs int64, remainingMs int64, resumedAtMs int64, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.StartQuiz.Load() || r.Ended.Load() || !r.Paused.CompareAndSwap(true, false) {
		return 0, 0, 0, false
	}
	nowMs := time.Now().UnixMilli()
	rem := r.RemainingMs
	if rem < 0 {
		rem = 0
	}
	if r.PausedAtMs > 0 && nowMs > r.PausedAtMs {
		r.TotalPausedMs += nowMs - r.PausedAtMs
	}
	r.PausedAtMs = 0
	r.RemainingMs = 0
	r.PauseReason = ""
	r.EventEndTime = nowMs + rem
	return r.EventEndTime, rem, nowMs, true
}

func (r *Room) GetPauseState() (paused bool, remainingMs int64, totalPausedMs int64, reason string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Paused.Load(), r.RemainingMs, r.TotalPausedMs, r.PauseReason
}

func (r *Room) Extend(extraSeconds int64) (newEndMs int64, remainingMs int64, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.StartQuiz.Load() || r.Ended.Load() || extraSeconds <= 0 {
		return 0, 0, false
	}
	deltaMs := extraSeconds * 1000
	if r.Paused.Load() {
		if r.RemainingMs < 0 {
			r.RemainingMs = 0
		}
		r.RemainingMs += deltaMs
		return r.EventEndTime, r.RemainingMs, true
	}
	nowMs := time.Now().UnixMilli()
	base := r.EventEndTime
	if base < nowMs {
		base = nowMs
	}
	r.EventEndTime = base + deltaMs
	return r.EventEndTime, r.EventEndTime - nowMs, true
}

func (r *Room) MarkSubmitted(userID uint) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.Participants[userID] || r.Kicked[userID] {
		return false
	}
	if r.Submitted == nil {
		r.Submitted = make(map[uint]bool)
	}
	r.Submitted[userID] = true
	return true
}

func (r *Room) IsSubmitted(userID uint) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Submitted[userID]
}

func (r *Room) GetSubmittedIDs() []uint {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]uint, 0, len(r.Submitted))
	for uid, ok := range r.Submitted {
		if ok {
			ids = append(ids, uid)
		}
	}
	return ids
}

func (r *Room) RecordViolation(userID uint) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Violations == nil {
		r.Violations = make(map[uint]int)
	}
	r.Violations[userID]++
	return r.Violations[userID]
}

func (r *Room) GetViolations() map[uint]int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	copied := make(map[uint]int, len(r.Violations))
	for uid, cnt := range r.Violations {
		copied[uid] = cnt
	}
	return copied
}

func (r *Room) SetCurrentQuestion(idx int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if idx < 0 {
		idx = 0
	}
	r.CurrentQuestionIdx = idx
	return r.CurrentQuestionIdx
}

func (r *Room) GetCurrentQuestion() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.CurrentQuestionIdx
}

func (r *Room) ExportPersistentState() RoomPersistentState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	participants := make([]uint, 0, len(r.Participants))
	for uid, ok := range r.Participants {
		if ok {
			participants = append(participants, uid)
		}
	}
	kicked := make([]uint, 0, len(r.Kicked))
	for uid, ok := range r.Kicked {
		if ok {
			kicked = append(kicked, uid)
		}
	}
	submitted := make([]uint, 0, len(r.Submitted))
	for uid, ok := range r.Submitted {
		if ok {
			submitted = append(submitted, uid)
		}
	}
	violations := make(map[uint]int, len(r.Violations))
	for uid, cnt := range r.Violations {
		violations[uid] = cnt
	}
	return RoomPersistentState{
		StartQuiz:          r.StartQuiz.Load(),
		Paused:             r.Paused.Load(),
		EventStartTime:     r.EventStartTime,
		EventEndTime:       r.EventEndTime,
		PausedAtMs:         r.PausedAtMs,
		RemainingMs:        r.RemainingMs,
		TotalPausedMs:      r.TotalPausedMs,
		PauseReason:        r.PauseReason,
		CurrentQuestionIdx: r.CurrentQuestionIdx,
		Participants:       participants,
		Kicked:             kicked,
		Submitted:          submitted,
		Violations:         violations,
	}
}

func (r *Room) sendToClients(targets []*Client, message any) {
	if len(targets) == 0 {
		return
	}
	raw, err := json.Marshal(message)
	if err != nil {
		log.Printf("WebSocket marshal error in room %s: %v", r.ID, err)
		return
	}
	pm, err := websocket.NewPreparedMessage(websocket.TextMessage, raw)
	if err != nil {
		log.Printf("WebSocket prepared message error in room %s: %v", r.ID, err)
		return
	}
	for _, client := range targets {
		if client == nil {
			continue
		}
		if sendErr := client.EnqueuePrepared(pm); sendErr != nil {
			if errors.Is(sendErr, ErrClientClosed) {
				r.UnregisterClient(client.UserID, client)
			} else if !errors.Is(sendErr, ErrClientSendBufferFull) {
				if verboseLogsFlag.Load() {
					log.Printf("WebSocket send error to user %d in room %s: %v", client.UserID, r.ID, sendErr)
				}
				r.UnregisterClient(client.UserID, client)
			}
		}
	}
}

func (r *Room) BroadcastAll(message any) {
	r.mu.RLock()
	targets := make([]*Client, 0, len(r.Clients))
	for _, c := range r.Clients {
		targets = append(targets, c)
	}
	r.mu.RUnlock()

	r.sendToClients(targets, message)
}

func (r *Room) BroadcastToStudents(message any) {
	r.mu.RLock()
	targets := make([]*Client, 0, len(r.Clients))
	for uid, c := range r.Clients {
		if c != nil && !c.IsHost && uid != r.TeacherID {
			targets = append(targets, c)
		}
	}
	r.mu.RUnlock()

	r.sendToClients(targets, message)
}

func (r *Room) BroadcastToHosts(message any) {
	r.mu.RLock()
	targets := make([]*Client, 0, len(r.Clients))
	for uid, c := range r.Clients {
		if c != nil && (c.IsHost || uid == r.TeacherID) {
			targets = append(targets, c)
		}
	}
	r.mu.RUnlock()

	r.sendToClients(targets, message)
}

func (r *Room) SendToTeacher(message any) {
	r.BroadcastToHosts(message)
}

func (r *Room) SendToStudent(userID uint, message any) {
	r.mu.RLock()
	student := r.Clients[userID]
	r.mu.RUnlock()

	if student != nil {
		r.sendToClients([]*Client{student}, message)
	}
}

func (r *Room) KickStudent(userID uint) bool {
	r.mu.Lock()
	if userID == r.TeacherID || (r.Clients[userID] != nil && r.Clients[userID].IsHost) {
		r.mu.Unlock()
		return false
	}
	wasPresent := r.Participants[userID] || r.Clients[userID] != nil
	r.Kicked[userID] = true
	delete(r.Participants, userID)
	client := r.Clients[userID]
	delete(r.Clients, userID)
	r.mu.Unlock()

	if client != nil {
		_ = client.WriteJSON(map[string]any{
			"type":    "remove_client",
			"message": "You have been removed from this quiz room by the host.",
			"payload": map[string]any{},
		})
		_ = client.Close()
	}
	return wasPresent
}

func (r *Room) CloseRoom() {
	r.mu.Lock()
	if r.autoEndTimer != nil {
		r.autoEndTimer.Stop()
		r.autoEndTimer = nil
	}
	targets := make([]*Client, 0, len(r.Clients))
	for uid, c := range r.Clients {
		targets = append(targets, c)
		delete(r.Clients, uid)
	}
	r.hostCount.Store(0)
	r.mu.Unlock()

	for _, c := range targets {
		if c != nil {
			_ = c.Close()
		}
	}
}
