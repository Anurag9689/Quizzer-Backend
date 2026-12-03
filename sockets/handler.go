package sockets

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/websocket"
	"gorm.io/datatypes"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

var sessionStore = utils.NewSessionStore()

const (
	MsgTypeAnswer           = "answer"
	MsgTypeAnswerAck        = "answer_ack"
	MsgTypeAnswerUpdate     = "answer_update"
	MsgTypeQuizProgress     = "progress"
	MsgTypeEndQuiz          = "end_quiz_event"
	MsgTypeQuizStarted      = "start_quiz_event"
	MsgTypePauseQuiz        = "pause_quiz_event"
	MsgTypeResumeQuiz       = "resume_quiz_event"
	MsgTypeTimerExtended    = "timer_extended"
	MsgTypeAnnouncement     = "host_announcement"
	MsgTypeIntegrityEvent   = "integrity_event"
	MsgTypeIntegrityAlert   = "integrity_alert"
	MsgTypeSubmitQuiz       = "submit_quiz"
	MsgTypeSubmissionConf   = "submission_confirmed"
	MsgTypeStudentSubmitted = "student_submitted"
	MsgTypeQuestionChanged  = "question_changed"
	MsgTypeGetClients       = "get_clients"
	MsgTypeRemoveClients    = "remove_clients"
	MsgTypeRemoveClient     = "remove_client"
	MsgTypeStudentsUpd      = "students_update"
	MsgTypeRoomJoined       = "room_joined"
	MsgTypeExitEvent        = "exit_event"
)

type PersistedRoomEnvelope struct {
	Room    socManager.RoomPersistentState    `json:"room"`
	Answers map[uint]map[int]utils.QuizAnswer `json:"answers,omitempty"`
}

func PersistRoomState(quizEventID uint, room *socManager.Room) {
	if db.DB == nil || room == nil || quizEventID == 0 {
		return
	}
	env := PersistedRoomEnvelope{
		Room:    room.ExportPersistentState(),
		Answers: sessionStore.SnapshotSession(quizEventID),
	}
	raw, err := json.Marshal(env)
	if err != nil {
		log.Printf("Warning: failed to marshal room state (%d): %v", quizEventID, err)
		return
	}
	j := datatypes.JSON(raw)
	if err := db.DB.Model(&models.QuizEvent{}).Where("id = ?", quizEventID).Update("room_state_json", &j).Error; err != nil {
		log.Printf("Warning: failed to persist room state (%d): %v", quizEventID, err)
	}
}

func RestoreActiveRoomsFromDB() {
	if db.DB == nil {
		return
	}
	var events []models.QuizEvent
	if err := db.DB.Where("status IN ?", []string{"pending", "active", "paused"}).Find(&events).Error; err != nil {
		log.Printf("Warning: failed to query active quiz events on startup: %v", err)
		return
	}
	for _, ev := range events {
		if ev.ChannelCode == nil || strings.TrimSpace(*ev.ChannelCode) == "" {
			continue
		}
		code := *ev.ChannelCode
		if ev.RoomStateJSON == nil || len(*ev.RoomStateJSON) == 0 {
			socManager.GetManager().CreateRoom(ev.ID, code, ev.UserID)
			continue
		}
		var env PersistedRoomEnvelope
		if err := json.Unmarshal(*ev.RoomStateJSON, &env); err != nil {
			log.Printf("Warning: failed to decode room state for quiz %d: %v", ev.ID, err)
			socManager.GetManager().CreateRoom(ev.ID, code, ev.UserID)
			continue
		}
		restoredRoom := socManager.GetManager().RestoreRoomFromState(ev.ID, code, ev.UserID, env.Room)
		sessionStore.RestoreSession(ev.ID, env.Answers)

		if env.Room.StartQuiz && !env.Room.Paused {
			remMs := env.Room.EventEndTime - time.Now().UnixMilli()
			eventCopy := ev
			if remMs <= 0 {
				log.Printf("Finalizing expired quiz %d recovered after restart", eventCopy.ID)
				if _, err := FinalizeAndBroadcastEnd(eventCopy, restoredRoom); err != nil {
					log.Printf("Failed finalizing recovered quiz %d: %v", eventCopy.ID, err)
				}
			} else {
				restoredRoom.SetAutoEndTimer(time.Duration(remMs)*time.Millisecond, func() {
					log.Printf("Auto-ending recovered quiz %d after remaining %dms timer", eventCopy.ID, remMs)
					if _, err := FinalizeAndBroadcastEnd(eventCopy, restoredRoom); err != nil {
						log.Printf("Auto-end recovered quiz %d failed: %v", eventCopy.ID, err)
					}
				})
			}
		}
	}
}

func GetSessionStore() *utils.SessionStore {
	return sessionStore
}

func FinalizeAndBroadcastEnd(quizEvent models.QuizEvent, room *socManager.Room) ([]utils.LeaderboardEntry, error) {
	if room != nil {
		if !room.Ended.CompareAndSwap(false, true) {
			return utils.BuildLeaderboard(quizEvent.ID)
		}
		room.Paused.Store(false)
		room.CancelAutoEndTimer()
	}

	leaderboard, err := utils.PrepareEndQuiz(quizEvent, sessionStore)
	if err != nil {
		return nil, err
	}

	if room != nil {
		room.BroadcastAll(map[string]any{
			"type": MsgTypeEndQuiz,
			"payload": map[string]any{
				"results":     true,
				"quiz_id":     quizEvent.ID,
				"leaderboard": leaderboard,
			},
		})
		channelCode := room.ID
		time.AfterFunc(2*time.Second, func() {
			socManager.GetManager().DeleteRoom(channelCode)
		})
	}

	return leaderboard, nil
}

func PushStudentsUpdate(room *socManager.Room) {
	pushStudentsUpdate(room)
}

func pushStudentsUpdate(room *socManager.Room) {
	if room == nil {
		return
	}
	ids := room.GetConnectedStudentIDs()
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	students := make([]map[string]any, 0, len(ids))
	joinedMap := make(map[uint]map[string]any, len(ids))

	if len(ids) > 0 {
		var users []models.User
		if err := db.DB.Preload("UserDetails").Where("id IN ?", ids).Find(&users).Error; err == nil {
			byID := make(map[uint]models.User, len(users))
			for _, u := range users {
				byID[u.ID] = u
			}
			for _, uid := range ids {
				u, ok := byID[uid]
				if !ok {
					continue
				}
				fullName := u.UserDetails.FullName
				if fullName == "" {
					fullName = u.Email
				}
				entry := map[string]any{
					"id":        u.ID,
					"email":     u.Email,
					"full_name": fullName,
					"user_type": u.UserType,
				}
				students = append(students, entry)
				joinedMap[u.ID] = entry
			}
		}
	}

	room.SendToTeacher(map[string]any{
		"type":            MsgTypeStudentsUpd,
		"students":        students,
		"JoinedStudents":  joinedMap,
		"submitted_ids":   room.GetSubmittedIDs(),
		"violations":      room.GetViolations(),
		"answered_matrix": sessionStore.GetAnsweredQuestionIDs(room.QuizEventID),
	})
}

func HandleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("WebSocket Upgrade Error:", err)
		return
	}

	tokenStr := strings.TrimSpace(r.URL.Query().Get("token"))
	if tokenStr == "" {
		authHeader := r.Header.Get("Authorization")
		if strings.HasPrefix(authHeader, "Bearer ") {
			tokenStr = strings.TrimPrefix(authHeader, "Bearer ")
		}
	}

	user, _, authErr := utils.AuthorizeToken(tokenStr)
	if authErr != nil {
		_ = conn.WriteJSON(map[string]string{"type": "error", "error": authErr.Error()})
		_ = conn.Close()
		return
	}

	channelCode := strings.TrimSpace(r.URL.Query().Get("channel_code"))
	manager := socManager.GetManager()
	room, exists := manager.GetRoom(channelCode)
	if !exists || room == nil {
		_ = conn.WriteJSON(map[string]string{"type": "error", "error": "room not found"})
		_ = conn.Close()
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "channel_code = ?", channelCode).Error; err != nil {
		_ = conn.WriteJSON(map[string]string{"type": "error", "error": "QuizEvent record not found"})
		_ = conn.Close()
		return
	}

	isHost := user.UserType == "admin" || (user.UserType == "teacher" && user.ID == room.TeacherID)
	if !isHost {
		if room.IsKicked(user.ID) {
			_ = conn.WriteJSON(map[string]string{"type": "error", "error": "you have been removed from this quiz room"})
			_ = conn.Close()
			return
		}
		if !room.IsParticipant(user.ID) {
			_ = conn.WriteJSON(map[string]string{"type": "error", "error": "not a participant; join the quiz first"})
			_ = conn.Close()
			return
		}
	}

	client := &socManager.Client{
		Conn:     conn,
		UserID:   user.ID,
		UserType: user.UserType,
		IsHost:   isHost,
	}

	room.RegisterClient(client)
	defer func() {
		room.UnregisterClient(user.ID, client)
		if !isHost && !room.Ended.Load() {
			pushStudentsUpdate(room)
		}
	}()

	welcomeMsg := "Congrats, you have joined the room! Please wait for the quiz event to start."
	if isHost {
		welcomeMsg = "Host connected. Share the channel code with students and start the quiz whenever ready."
	}

	startMs, endMs := room.GetTimeBounds()
	paused, remainingMs, _, pauseReason := room.GetPauseState()

	pacingMode := "self_paced"
	if quizJson, jsonErr := quizEvent.GetQuizJsonFileMap(); jsonErr == nil {
		settings := utils.ExtractQuizSettings(quizJson)
		pacingMode = settings.PacingMode
	}

	var savedAnswers map[int]utils.QuizAnswer
	if !isHost {
		savedAnswers = sessionStore.GetUserAnswers(quizEvent.ID, user.ID)
	}

	if err := client.WriteJSON(map[string]any{
		"type":                   MsgTypeRoomJoined,
		"message":                welcomeMsg,
		"is_teacher":             isHost,
		"is_host":                isHost,
		"quiz_id":                quizEvent.ID,
		"quiz_event_name":        quizEvent.QuizEventName,
		"channel_code":           channelCode,
		"quiz_started":           room.StartQuiz.Load(),
		"quiz_paused":            paused,
		"remaining_ms":           remainingMs,
		"pause_reason":           pauseReason,
		"start_time":             startMs,
		"end_time":               endMs,
		"quiz_ended":             room.Ended.Load(),
		"pacing_mode":            pacingMode,
		"current_question_index": room.GetCurrentQuestion(),
		"submitted":              !isHost && room.IsSubmitted(user.ID),
		"saved_answers":          savedAnswers,
	}); err != nil {
		return
	}

	pushStudentsUpdate(room)

	if room.StartQuiz.Load() && !room.Ended.Load() {
		if quizJson, err := quizEvent.GetQuizJsonFileMap(); err == nil {
			payloadQuiz := quizJson
			if !isHost {
				payloadQuiz = utils.SanitizeQuizForStudent(quizJson)
			}
			_ = client.WriteJSON(map[string]any{
				"type": MsgTypeQuizStarted,
				"payload": map[string]any{
					"quiz_id":                quizEvent.ID,
					"start_time":             startMs,
					"end_time":               endMs,
					"paused":                 paused,
					"remaining_ms":           remainingMs,
					"pause_reason":           pauseReason,
					"current_question_index": room.GetCurrentQuestion(),
					"quiz_json":              payloadQuiz,
				},
			})
		}
	}

	for {
		var msg struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}

		if err := conn.ReadJSON(&msg); err != nil {
			log.Printf("WebSocket read closed (user %d, room %s): %v", user.ID, channelCode, err)
			break
		}

		switch msg.Type {
		case MsgTypeGetClients:
			if isHost {
				pushStudentsUpdate(room)
			}

		case MsgTypeRemoveClients:
			if isHost {
				var req struct {
					ClientList []uint `json:"client_list"`
				}
				if err := json.Unmarshal(msg.Payload, &req); err != nil {
					_ = client.WriteJSON(map[string]string{"type": "error", "error": "invalid client_list payload"})
					continue
				}
				removed := make([]uint, 0, len(req.ClientList))
				for _, targetID := range req.ClientList {
					if room.KickStudent(targetID) {
						removed = append(removed, targetID)
					}
				}
				if len(removed) > 0 {
					PersistRoomState(quizEvent.ID, room)
					utils.RecordAudit(user, "quiz.kick_student", "quiz_event", quizEvent.ID, map[string]any{
						"removed": removed,
					})
					_ = client.WriteJSON(map[string]any{
						"type":    "clients_removed",
						"message": fmt.Sprintf("Removed %d participant(s)", len(removed)),
						"removed": removed,
					})
					pushStudentsUpdate(room)
				}
			}

		case MsgTypeAnswer:
			if !isHost && room.StartQuiz.Load() && !room.Ended.Load() {
				if room.Paused.Load() {
					_ = client.WriteJSON(map[string]any{
						"type":  "error",
						"code":  "QUIZ_PAUSED",
						"error": "Quiz is currently paused by the host",
					})
					continue
				}
				if room.IsSubmitted(user.ID) {
					_ = client.WriteJSON(map[string]any{
						"type":  "error",
						"code":  "ALREADY_SUBMITTED",
						"error": "You have already finalized your quiz submission",
					})
					continue
				}
				handleAnswerSubmission(room, client, msg.Payload)
			}

		case MsgTypeSubmitQuiz:
			if !isHost && room.StartQuiz.Load() && !room.Ended.Load() {
				if room.MarkSubmitted(user.ID) {
					PersistRoomState(quizEvent.ID, room)
					answeredCount := len(sessionStore.GetAnsweredQuestionIDs(quizEvent.ID)[user.ID])
					nowMs := time.Now().UnixMilli()
					_ = client.WriteJSON(map[string]any{
						"type":           MsgTypeSubmissionConf,
						"answered_count": answeredCount,
						"timestamp":      nowMs,
					})
					room.BroadcastToHosts(map[string]any{
						"type":           MsgTypeStudentSubmitted,
						"user_id":        user.ID,
						"answered_count": answeredCount,
						"timestamp":      nowMs,
					})
					pushStudentsUpdate(room)
				}
			}

		case MsgTypeIntegrityEvent:
			if !isHost && room.StartQuiz.Load() && !room.Ended.Load() && !room.Paused.Load() && !room.IsSubmitted(user.ID) {
				var req struct {
					Kind string `json:"kind"`
				}
				_ = json.Unmarshal(msg.Payload, &req)
				kind := strings.TrimSpace(req.Kind)
				if kind == "" {
					kind = "focus_lost"
				}
				count := room.RecordViolation(user.ID)
				PersistRoomState(quizEvent.ID, room)
				room.BroadcastToHosts(map[string]any{
					"type":      MsgTypeIntegrityAlert,
					"user_id":   user.ID,
					"kind":      kind,
					"count":     count,
					"timestamp": time.Now().UnixMilli(),
				})
				pushStudentsUpdate(room)
			}

		case MsgTypeAnnouncement:
			if isHost {
				var req struct {
					Message string `json:"message"`
				}
				if err := json.Unmarshal(msg.Payload, &req); err != nil {
					_ = client.WriteJSON(map[string]string{"type": "error", "error": "invalid announcement payload"})
					continue
				}
				text := strings.TrimSpace(req.Message)
				if text == "" {
					continue
				}
				sender := user.UserDetails.FullName
				if sender == "" {
					sender = user.Email
				}
				utils.RecordAudit(user, "quiz.announcement", "quiz_event", quizEvent.ID, map[string]any{"message": text})
				room.BroadcastAll(map[string]any{
					"type":      MsgTypeAnnouncement,
					"message":   text,
					"sender":    sender,
					"timestamp": time.Now().UnixMilli(),
				})
			}

		case MsgTypeExitEvent:
			return

		default:
			log.Printf("Unknown WebSocket message type %q from user %d", msg.Type, user.ID)
		}
	}
}

func handleAnswerSubmission(room *socManager.Room, client *socManager.Client, payload json.RawMessage) {
	var answer utils.QuizAnswer
	if err := json.Unmarshal(payload, &answer); err != nil {
		log.Printf("Error decoding answer from user %d: %v", client.UserID, err)
		return
	}
	if answer.QuestionID <= 0 {
		return
	}
	answer.Timestamp = time.Now().UnixMilli()

	answeredCount := sessionStore.RecordAnswer(room.QuizEventID, client.UserID, answer)
	answeredIDs := sessionStore.GetAnsweredQuestionIDs(room.QuizEventID)[client.UserID]
	PersistRoomState(room.QuizEventID, room)

	_ = client.WriteJSON(map[string]any{
		"type":           MsgTypeAnswerAck,
		"question_id":    answer.QuestionID,
		"answered_count": answeredCount,
		"timestamp":      answer.Timestamp,
	})

	room.SendToTeacher(map[string]any{
		"type":                  MsgTypeAnswerUpdate,
		"user_id":               client.UserID,
		"question_id":           answer.QuestionID,
		"answered_count":        answeredCount,
		"answered_question_ids": answeredIDs,
		"timestamp":             answer.Timestamp,
	})
}
