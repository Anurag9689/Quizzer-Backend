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
	"OnlineQuizSystem/utils"

	"github.com/gorilla/mux"
)

func generateChannelCode() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func CreateQuizEvent(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	if user.UserType != "admin" && user.UserType != "teacher" {
		utils.WriteError(w, http.StatusForbidden, "Unauthorized: Only admins & teachers can create QuizEvent")
		return
	}

	var reqBody struct {
		QuizEventName string         `json:"quiz_event_name"`
		QuizJson      map[string]any `json:"quiz_json"`
	}

	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	reqBody.QuizEventName = strings.TrimSpace(reqBody.QuizEventName)
	if reqBody.QuizEventName == "" {
		utils.WriteError(w, http.StatusBadRequest, "quiz_event_name is required")
		return
	}
	if reqBody.QuizJson == nil {
		utils.WriteError(w, http.StatusBadRequest, "quiz_json is required")
		return
	}
	questions, ok := reqBody.QuizJson["questions"].([]any)
	if !ok || len(questions) == 0 {
		utils.WriteError(w, http.StatusBadRequest, "quiz_json.questions must be a non-empty array")
		return
	}
	dur, ok := reqBody.QuizJson["duration"].(float64)
	if !ok || dur <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "quiz_json.duration must be a positive number (seconds)")
		return
	}

	if st, ok := reqBody.QuizJson["status"].(string); !ok || strings.TrimSpace(st) == "" {
		reqBody.QuizJson["status"] = "pending"
	}

	channelCode := generateChannelCode()

	newQuizEvent := models.QuizEvent{
		QuizEventName: reqBody.QuizEventName,
		ChannelCode:   &channelCode,
		Status:        "pending",
		UserID:        user.ID,
	}

	if _, err := newQuizEvent.SetQuizJsonFileMap(reqBody.QuizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Internal json file writing error: "+err.Error())
		return
	}

	if err := db.DB.Create(&newQuizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to create QuizEvent: "+err.Error())
		return
	}

	socManager.GetManager().CreateRoom(newQuizEvent.ID, channelCode, user.ID)

	utils.WriteJSON(w, http.StatusCreated, map[string]any{
		"channel_code":  channelCode,
		"status":        "created",
		"quiz_event":    newQuizEvent,
		"websocket_url": utils.BuildWebSocketURL(r, channelCode),
		"message":       "Room created. Join as host and start the quiz event when ready.",
	})
	log.Printf("Created quiz event %d with channel code %s", newQuizEvent.ID, channelCode)
}

func ListTeacherQuizEvents(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	if user.UserType != "admin" && user.UserType != "teacher" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: teacher or admin role required")
		return
	}

	query := db.DB.Preload("EventResults")
	if !(user.UserType == "admin" && strings.EqualFold(r.URL.Query().Get("all"), "true")) {
		query = query.Where("user_id = ?", user.ID)
	}

	var quizzes []models.QuizEvent
	if err := query.Order("created_at DESC").Find(&quizzes).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to fetch quiz events")
		return
	}

	manager := socManager.GetManager()
	out := make([]map[string]any, 0, len(quizzes))
	for _, q := range quizzes {
		qCount := 0
		var duration float64
		quizStatus := q.Status
		if quizJson, jsonErr := q.GetQuizJsonFileMap(); jsonErr == nil {
			if qs, ok := quizJson["questions"].([]any); ok {
				qCount = len(qs)
			}
			if d, ok := quizJson["duration"].(float64); ok {
				duration = d
			}
			if s, ok := quizJson["status"].(string); ok && s != "" {
				quizStatus = s
			}
		}

		roomActive := false
		if q.ChannelCode != nil {
			_, roomActive = manager.GetRoom(*q.ChannelCode)
		}

		out = append(out, map[string]any{
			"id":              q.ID,
			"created_at":      q.CreatedAt,
			"quiz_event_name": q.QuizEventName,
			"channel_code":    q.ChannelCode,
			"status":          quizStatus,
			"user_id":         q.UserID,
			"question_count":  qCount,
			"duration":        duration,
			"result_count":    len(q.EventResults),
			"room_active":     roomActive,
		})
	}

	utils.WriteJSON(w, http.StatusOK, out)
}

func GetQuizDetail(w http.ResponseWriter, r *http.Request) {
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
	if err := db.DB.First(&quizEvent, quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}

	quizJson, jsonErr := quizEvent.GetQuizJsonFileMap()
	if jsonErr != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to read quiz data")
		return
	}

	if user.UserType != "admin" && quizEvent.UserID != user.ID && quizEvent.Status != "completed" {
		quizJson = utils.SanitizeQuizForStudent(quizJson)
	}

	var roomActive bool
	var quizStarted bool
	var startMs, endMs int64
	if quizEvent.ChannelCode != nil {
		if room, exists := socManager.GetManager().GetRoom(*quizEvent.ChannelCode); exists && room != nil {
			roomActive = true
			quizStarted = room.StartQuiz.Load()
			startMs, endMs = room.GetTimeBounds()
		}
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_event":   quizEvent,
		"quiz_json":    quizJson,
		"room_active":  roomActive,
		"quiz_started": quizStarted,
		"start_time":   startMs,
		"end_time":     endMs,
	})
}

func GetQuizResults(w http.ResponseWriter, r *http.Request) {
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
	if err := db.DB.First(&quizEvent, quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}

	if user.UserType != "admin" && quizEvent.UserID != user.ID {
		var ownResult models.EventResult
		if err := db.DB.Where("quiz_event_id = ? AND user_id = ?", quizEvent.ID, user.ID).First(&ownResult).Error; err != nil {
			utils.WriteError(w, http.StatusForbidden, "Forbidden: only the host, admin, or participants can view results")
			return
		}
	}

	leaderboard, err := utils.BuildLeaderboard(quizEvent.ID)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to load leaderboard")
		return
	}

	var totalScore, highestScore int
	questionStats := make(map[int]map[string]any)
	for _, entry := range leaderboard {
		totalScore += entry.ExpScore
		if entry.ExpScore > highestScore {
			highestScore = entry.ExpScore
		}
		if breakdown, ok := entry.ExtraInfoJson["question_breakdown"].([]any); ok {
			for _, item := range breakdown {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				qIDFloat, _ := m["question_id"].(float64)
				qID := int(qIDFloat)
				stat, exists := questionStats[qID]
				if !exists {
					stat = map[string]any{
						"question_id": qID,
						"text":        m["text"],
						"type":        m["type"],
						"correct":     0,
						"attempts":    0,
					}
					questionStats[qID] = stat
				}
				stat["attempts"] = stat["attempts"].(int) + 1
				if c, ok := m["correct"].(bool); ok && c {
					stat["correct"] = stat["correct"].(int) + 1
				}
			}
		}
	}

	avgScore := 0.0
	if len(leaderboard) > 0 {
		avgScore = float64(totalScore) / float64(len(leaderboard))
	}

	var totalPossiblePoints int
	if quizJson, jsonErr := quizEvent.GetQuizJsonFileMap(); jsonErr == nil {
		if qs, ok := quizJson["questions"].([]any); ok {
			for _, q := range qs {
				if qm, ok := q.(map[string]any); ok {
					if pts, ok := qm["points"].(float64); ok {
						totalPossiblePoints += int(pts)
					}
				}
			}
		}
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_event":            quizEvent,
		"leaderboard":           leaderboard,
		"total_participants":    len(leaderboard),
		"average_score":         avgScore,
		"highest_score":         highestScore,
		"total_possible_points": totalPossiblePoints,
		"question_stats":        questionStats,
	})
}
