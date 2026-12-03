package socManager

import (
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type Client struct {
	Conn     *websocket.Conn
	UserID   uint
	UserType string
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
	ID             string
	QuizEventID    uint
	TeacherID      uint
	EventStartTime int64
	EventEndTime   int64
	StartQuiz      atomic.Bool
	Ended          atomic.Bool
	Clients        map[uint]*Client
	Participants   map[uint]bool
	Kicked         map[uint]bool
	autoEndTimer   *time.Timer
	mu             sync.RWMutex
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
	}

	m.mu.Lock()
	if old, exists := m.Rooms[channelCode]; exists && old != nil {
		old.CloseRoom()
	}
	m.Rooms[channelCode] = room
	m.mu.Unlock()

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
	for uid := range r.Clients {
		if uid != r.TeacherID {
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
		if uid != r.TeacherID {
			targets = append(targets, c)
		}
	}
	r.mu.RUnlock()

	r.sendToClients(targets, message)
}

func (r *Room) SendToTeacher(message any) {
	r.mu.RLock()
	teacher := r.Clients[r.TeacherID]
	r.mu.RUnlock()

	if teacher != nil {
		r.sendToClients([]*Client{teacher}, message)
	}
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
	if userID == r.TeacherID {
		return false
	}

	r.mu.Lock()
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
