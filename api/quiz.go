package api

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"
)

func StartQuiz(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quizEvent.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this event")
		return
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Unable to read quiz JSON file: "+err.Error())
		return
	}

	if quizEvent.Status == "completed" || quizJson["status"] == "completed" {
		utils.WriteError(w, http.StatusBadRequest, "Quiz has already completed")
		return
	}

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	room, exists := socManager.GetManager().GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Active room not found for this quiz event")
		return
	}

	quizDurationFloat, ok := quizJson["duration"].(float64)
	if !ok || quizDurationFloat <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Duration must be a positive number")
		return
	}

	if !room.StartQuiz.CompareAndSwap(false, true) {
		utils.WriteError(w, http.StatusBadRequest, "Quiz has already started")
		return
	}

	quizDurationSecs := int64(quizDurationFloat)
	startMs := time.Now().UnixMilli()
	endMs := startMs + quizDurationSecs*1000

	quizJson["status"] = "active"
	quizJson["event_start_time"] = startMs
	quizJson["event_end_time"] = endMs
	quizEvent.Status = "active"
	if _, err := quizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		room.StartQuiz.Store(false)
		utils.WriteError(w, http.StatusInternalServerError, "Failed to persist active quiz state")
		return
	}
	if err := db.DB.Save(&quizEvent).Error; err != nil {
		room.StartQuiz.Store(false)
		utils.WriteError(w, http.StatusInternalServerError, "Failed to start quiz")
		return
	}
	utils.InvalidateQuizCache(quizEvent.ID, channelCode)

	room.SetTimeBounds(startMs, endMs)

	sanitizedQuiz := utils.SanitizeQuizForStudent(quizJson)
	room.BroadcastToStudents(map[string]any{
		"type": sockets.MsgTypeQuizStarted,
		"payload": map[string]any{
			"quiz_id":    quizEvent.ID,
			"start_time": startMs,
			"end_time":   endMs,
			"quiz_json":  sanitizedQuiz,
		},
	})
	room.SendToTeacher(map[string]any{
		"type": sockets.MsgTypeQuizStarted,
		"payload": map[string]any{
			"quiz_id":    quizEvent.ID,
			"start_time": startMs,
			"end_time":   endMs,
			"quiz_json":  quizJson,
		},
	})

	eventCopy := quizEvent
	room.SetAutoEndTimer(time.Duration(quizDurationSecs)*time.Second, func() {
		log.Printf("Auto-ending quiz %d after %ds timer", eventCopy.ID, quizDurationSecs)
		if _, endErr := sockets.FinalizeAndBroadcastEnd(eventCopy, room); endErr != nil {
			log.Printf("Auto-end quiz %d failed: %v", eventCopy.ID, endErr)
		}
	})

	sockets.PersistRoomState(quizEvent.ID, room)

	log.Printf("Started quiz %d (room %s, duration %ds)", quizEvent.ID, channelCode, quizDurationSecs)
	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":     "quiz started",
		"quiz_id":    quizEvent.ID,
		"start_time": startMs,
		"end_time":   endMs,
	})
}

func EndQuiz(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quiz models.QuizEvent
	if err := db.DB.First(&quiz, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quiz.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this quiz")
		return
	}

	var room *socManager.Room
	if quiz.ChannelCode != nil {
		room, _ = socManager.GetManager().GetRoom(*quiz.ChannelCode)
	}

	leaderboard, err := sockets.FinalizeAndBroadcastEnd(quiz, room)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to finalize quiz: "+err.Error())
		return
	}

	utils.RecordAudit(user, "quiz.end", "quiz_event", quiz.ID, nil)

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":      "quiz finalized",
		"quiz_id":     quiz.ID,
		"leaderboard": leaderboard,
	})
}

func PauseQuiz(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quizEvent.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this event")
		return
	}

	var req struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	req.Reason = strings.TrimSpace(req.Reason)

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	room, exists := socManager.GetManager().GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Active room not found for this quiz event")
		return
	}

	remainingMs, pausedAtMs, ok := room.Pause(req.Reason)
	if !ok {
		utils.WriteError(w, http.StatusBadRequest, "Quiz cannot be paused (must be active and not already paused or ended)")
		return
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Unable to read quiz JSON file: "+err.Error())
		return
	}

	quizJson["status"] = "paused"
	quizEvent.Status = "paused"
	if _, err := quizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to persist paused state")
		return
	}
	if err := db.DB.Save(&quizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to update quiz status")
		return
	}
	utils.InvalidateQuizCache(quizEvent.ID, channelCode)

	sockets.PersistRoomState(quizEvent.ID, room)
	utils.RecordAudit(user, "quiz.pause", "quiz_event", quizEvent.ID, map[string]any{
		"reason":       req.Reason,
		"remaining_ms": remainingMs,
	})

	room.BroadcastAll(map[string]any{
		"type": sockets.MsgTypePauseQuiz,
		"payload": map[string]any{
			"quiz_id":      quizEvent.ID,
			"paused_at":    pausedAtMs,
			"remaining_ms": remainingMs,
			"reason":       req.Reason,
		},
	})

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":       "paused",
		"quiz_id":      quizEvent.ID,
		"paused_at":    pausedAtMs,
		"remaining_ms": remainingMs,
		"reason":       req.Reason,
	})
}

func ResumeQuiz(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quizEvent.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this event")
		return
	}

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	room, exists := socManager.GetManager().GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Active room not found for this quiz event")
		return
	}

	newEndMs, remainingMs, resumedAtMs, ok := room.Resume()
	if !ok {
		utils.WriteError(w, http.StatusBadRequest, "Quiz is not currently paused")
		return
	}

	if remainingMs <= 0 {
		leaderboard, endErr := sockets.FinalizeAndBroadcastEnd(quizEvent, room)
		if endErr != nil {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to finalize expired quiz: "+endErr.Error())
			return
		}
		utils.RecordAudit(user, "quiz.end", "quiz_event", quizEvent.ID, map[string]any{"via": "resume_expired"})
		utils.WriteJSON(w, http.StatusOK, map[string]any{
			"status":      "quiz finalized",
			"quiz_id":     quizEvent.ID,
			"leaderboard": leaderboard,
		})
		return
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Unable to read quiz JSON file: "+err.Error())
		return
	}

	quizJson["status"] = "active"
	quizJson["event_end_time"] = newEndMs
	quizEvent.Status = "active"
	if _, err := quizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to persist resumed quiz state")
		return
	}
	if err := db.DB.Save(&quizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to update quiz status")
		return
	}
	utils.InvalidateQuizCache(quizEvent.ID, channelCode)

	eventCopy := quizEvent
	room.SetAutoEndTimer(time.Duration(remainingMs)*time.Millisecond, func() {
		log.Printf("Auto-ending resumed quiz %d after remaining %dms timer", eventCopy.ID, remainingMs)
		if _, endErr := sockets.FinalizeAndBroadcastEnd(eventCopy, room); endErr != nil {
			log.Printf("Auto-end quiz %d failed: %v", eventCopy.ID, endErr)
		}
	})

	sockets.PersistRoomState(quizEvent.ID, room)
	utils.RecordAudit(user, "quiz.resume", "quiz_event", quizEvent.ID, map[string]any{
		"end_time":     newEndMs,
		"remaining_ms": remainingMs,
	})

	room.BroadcastAll(map[string]any{
		"type": sockets.MsgTypeResumeQuiz,
		"payload": map[string]any{
			"quiz_id":      quizEvent.ID,
			"end_time":     newEndMs,
			"resumed_at":   resumedAtMs,
			"remaining_ms": remainingMs,
		},
	})

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":       "active",
		"quiz_id":      quizEvent.ID,
		"end_time":     newEndMs,
		"resumed_at":   resumedAtMs,
		"remaining_ms": remainingMs,
	})
}

func ExtendQuizTime(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quizEvent.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this event")
		return
	}

	var req struct {
		ExtraSeconds int64 `json:"extra_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.ExtraSeconds < 10 || req.ExtraSeconds > 3600 {
		utils.WriteError(w, http.StatusBadRequest, "extra_seconds must be between 10 and 3600")
		return
	}

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	room, exists := socManager.GetManager().GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Active room not found for this quiz event")
		return
	}

	newEndMs, remainingMs, ok := room.Extend(req.ExtraSeconds)
	if !ok {
		utils.WriteError(w, http.StatusBadRequest, "Quiz must be started and not ended to extend time")
		return
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to read quiz JSON")
		return
	}

	if durFloat, ok := quizJson["duration"].(float64); ok {
		quizJson["duration"] = durFloat + float64(req.ExtraSeconds)
	}
	if !room.Paused.Load() && newEndMs > 0 {
		quizJson["event_end_time"] = newEndMs
		eventCopy := quizEvent
		room.SetAutoEndTimer(time.Duration(remainingMs)*time.Millisecond, func() {
			log.Printf("Auto-ending extended quiz %d after %dms timer", eventCopy.ID, remainingMs)
			if _, endErr := sockets.FinalizeAndBroadcastEnd(eventCopy, room); endErr != nil {
				log.Printf("Auto-end quiz %d failed: %v", eventCopy.ID, endErr)
			}
		})
	}
	_, _ = quizEvent.SetQuizJsonFileMap(quizJson)
	_ = db.DB.Save(&quizEvent).Error
	utils.InvalidateQuizCache(quizEvent.ID, channelCode)

	sockets.PersistRoomState(quizEvent.ID, room)
	utils.RecordAudit(user, "quiz.extend_time", "quiz_event", quizEvent.ID, map[string]any{
		"extra_seconds": req.ExtraSeconds,
		"end_time":      newEndMs,
	})

	room.BroadcastAll(map[string]any{
		"type": sockets.MsgTypeTimerExtended,
		"payload": map[string]any{
			"quiz_id":       quizEvent.ID,
			"extra_seconds": req.ExtraSeconds,
			"end_time":      newEndMs,
			"remaining_ms":  remainingMs,
			"paused":        room.Paused.Load(),
		},
	})

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":        "extended",
		"quiz_id":       quizEvent.ID,
		"extra_seconds": req.ExtraSeconds,
		"end_time":      newEndMs,
		"remaining_ms":  remainingMs,
	})
}

func AdvanceQuestion(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quizEvent.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this event")
		return
	}

	var req struct {
		QuestionIndex int `json:"question_index"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Unable to read quiz data")
		return
	}
	qs, _ := quizJson["questions"].([]any)
	idx := req.QuestionIndex
	if idx < 0 {
		idx = 0
	}
	if len(qs) > 0 && idx >= len(qs) {
		idx = len(qs) - 1
	}

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	room, exists := socManager.GetManager().GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Active room not found")
		return
	}

	setIdx := room.SetCurrentQuestion(idx)
	sockets.PersistRoomState(quizEvent.ID, room)
	room.BroadcastAll(map[string]any{
		"type": sockets.MsgTypeQuestionChanged,
		"payload": map[string]any{
			"quiz_id":        quizEvent.ID,
			"question_index": setIdx,
		},
	})

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_id":        quizEvent.ID,
		"question_index": setIdx,
	})
}

func SubmitQuizAttempt(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, "id = ?", quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	room, exists := socManager.GetManager().GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Active room not found")
		return
	}
	if !room.StartQuiz.Load() || room.Ended.Load() {
		utils.WriteError(w, http.StatusBadRequest, "Quiz is not active")
		return
	}
	if !room.MarkSubmitted(user.ID) {
		utils.WriteError(w, http.StatusForbidden, "Not a participant in this room")
		return
	}

	sockets.PersistRoomState(quizEvent.ID, room)
	answeredCount := len(sockets.GetSessionStore().GetAnsweredQuestionIDs(quizEvent.ID)[user.ID])
	nowMs := time.Now().UnixMilli()

	room.SendToStudent(user.ID, map[string]any{
		"type":           sockets.MsgTypeSubmissionConf,
		"answered_count": answeredCount,
		"timestamp":      nowMs,
	})
	room.BroadcastToHosts(map[string]any{
		"type":           sockets.MsgTypeStudentSubmitted,
		"user_id":        user.ID,
		"answered_count": answeredCount,
		"timestamp":      nowMs,
	})
	sockets.PushStudentsUpdate(room)

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":         "submitted",
		"quiz_id":        quizEvent.ID,
		"answered_count": answeredCount,
	})
}
