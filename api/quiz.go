package api

import (
	"log"
	"net/http"
	"strconv"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/mux"
)

func StartQuiz(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	quizID, err := strconv.Atoi(mux.Vars(r)["id"])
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

	quizID, err := strconv.Atoi(mux.Vars(r)["id"])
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

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":      "quiz finalized",
		"quiz_id":     quiz.ID,
		"leaderboard": leaderboard,
	})
}
