package socManager

import (
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type Client struct {
	Conn     *websocket.Conn
	UserID   uint
	UserType string
	IsHost   bool
	writeMu  sync.Mutex
}

func (c *Client) WriteJSON(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.Conn == nil {
		return errors.New("nil websocket connection")
	}
	return c.Conn.WriteJSON(v)
}

func (c *Client) Close() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.Conn == nil {
		return nil
	}
	return c.Conn.Close()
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

type Manager struct {
	Rooms map[string]*Room
	mu    sync.RWMutex
}

var manager = &Manager{
	Rooms: make(map[string]*Room),
}

func GetManager() *Manager {
	return manager
}

func (m *Manager) CreateRoom(quizEventID uint, channelCode string, teacherID uint) *Room {
	log.Printf("Creating room - quizEventID: %d | channel_code: %s | teacherID: %d", quizEventID, channelCode, teacherID)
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

	m.mu.Lock()
	if old, exists := m.Rooms[channelCode]; exists && old != nil {
		old.CloseRoom()
	}
	m.Rooms[channelCode] = room
	m.mu.Unlock()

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
	m.mu.RLock()
	defer m.mu.RUnlock()
	room, exists := m.Rooms[channelCode]
	return room, exists
}

func (m *Manager) DeleteRoom(channelCode string) {
	m.mu.Lock()
	room, exists := m.Rooms[channelCode]
	if exists {
		delete(m.Rooms, channelCode)
	}
	m.mu.Unlock()
	if exists && room != nil {
		room.CloseRoom()
	}
}

func (m *Manager) Reset() {
	m.mu.Lock()
	rooms := make([]*Room, 0, len(m.Rooms))
	for _, r := range m.Rooms {
		if r != nil {
			rooms = append(rooms, r)
		}
	}
	m.Rooms = make(map[string]*Room)
	m.mu.Unlock()

	for _, r := range rooms {
		r.CloseRoom()
	}
}

func (m *Manager) GetAllRoomsSnapshot() []RoomSnapshot {
	m.mu.RLock()
	rooms := make([]*Room, 0, len(m.Rooms))
	for _, r := range m.Rooms {
		if r != nil {
			rooms = append(rooms, r)
		}
	}
	m.mu.RUnlock()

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

func (r *Room) RegisterClient(client *Client) {
	r.mu.Lock()
	old := r.Clients[client.UserID]
	r.Clients[client.UserID] = client
	r.mu.Unlock()

	if old != nil && old != client {
		_ = old.Close()
	}
	log.Printf("Client %d (%s) joined room %s", client.UserID, client.UserType, r.ID)
}

func (r *Room) UnregisterClient(userID uint, client *Client) {
	r.mu.Lock()
	removed := false
	if cur, ok := r.Clients[userID]; ok && (client == nil || cur == client) {
		delete(r.Clients, userID)
		removed = true
	}
	r.mu.Unlock()

	if client != nil {
		_ = client.Close()
	}
	if removed {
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
	for _, client := range targets {
		if client == nil {
			continue
		}
		if err := client.WriteJSON(message); err != nil {
			log.Printf("WebSocket send error to user %d in room %s: %v", client.UserID, r.ID, err)
			r.UnregisterClient(client.UserID, client)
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
	r.mu.Unlock()

	for _, c := range targets {
		if c != nil {
			_ = c.Close()
		}
	}
}
