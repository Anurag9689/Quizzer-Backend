package api

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"
)

func JoinQuizEvent(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	var req struct {
		ChannelCode string `json:"channel_code"`
		Passcode    string `json:"passcode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	channelCode := strings.TrimSpace(req.ChannelCode)
	if channelCode == "" {
		utils.WriteError(w, http.StatusBadRequest, "channel_code is required")
		return
	}

	cached, statusCode, err := utils.GetCachedQuizByChannel(channelCode)
	if err != nil || cached == nil {
		if statusCode == http.StatusInternalServerError {
			utils.WriteError(w, http.StatusInternalServerError, "Quiz event configuration is unreadable: "+err.Error())
		} else {
			utils.WriteError(w, http.StatusNotFound, "Quiz event not found")
		}
		return
	}
	quizEvent := cached.QuizEvent

	manager := socManager.GetManager()
	room, exists := manager.GetRoom(channelCode)
	if !exists || room == nil {
		utils.WriteError(w, http.StatusNotFound, "Room for this quiz event is not active")
		return
	}

	if user.ID == quizEvent.UserID {
		utils.WriteError(w, http.StatusBadRequest, "You are the host of this quiz; open the Host Room instead of joining as a student")
		return
	}

	if room.IsKicked(user.ID) {
		utils.WriteError(w, http.StatusForbidden, "You were removed from this quiz event by the host")
		return
	}

	isRejoin := room.IsParticipant(user.ID)
	if quizEvent.AccessPasscode != "" && !isRejoin && strings.TrimSpace(req.Passcode) != quizEvent.AccessPasscode {
		utils.WriteJSON(w, http.StatusForbidden, map[string]any{
			"error":             "Valid room passcode is required",
			"message":           "Valid room passcode is required",
			"passcode_required": true,
		})
		return
	}

	quizStatus := cached.QuizStatus
	if quizStatus == "completed" || room.Ended.Load() {
		utils.WriteError(w, http.StatusForbidden, "Quiz has already ended")
		return
	}
	if quizStatus != "pending" && !isRejoin {
		utils.WriteError(w, http.StatusForbidden, "Quiz has already started and is no longer accepting new participants")
		return
	}

	if !room.AddParticipant(user.ID) {
		utils.WriteError(w, http.StatusForbidden, "Unable to join quiz room")
		return
	}
	sockets.SchedulePersistRoomState(quizEvent.ID, room)

	quizEvent.AccessPasscode = ""
	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"status":        "joined",
		"quiz_event":    quizEvent,
		"quiz_json":     cached.SanitizedStudentJSON,
		"websocket_url": utils.BuildWebSocketURL(r, channelCode),
		"message":       "Joined the room. Connect via WebSocket and wait for the host to start.",
	})
	if utils.VerboseLogsEnabled() {
		log.Printf("User %d joined quiz %d (channel %s)", user.ID, quizEvent.ID, channelCode)
	}
}

func GetStudentResults(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	var results []models.EventResult
	if err := db.DB.Preload("QuizEvent").
		Where("user_id = ?", user.ID).
		Order("created_at DESC").
		Find(&results).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to load student results")
		return
	}

	utils.WriteJSON(w, http.StatusOK, results)
}
