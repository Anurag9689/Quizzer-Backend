package api

import (
	"encoding/json"
	"fmt"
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

	for idx, q := range questions {
		qMap, ok := q.(map[string]any)
		if !ok {
			continue
		}
		if rawHTML, ok := qMap["content_html"].(string); ok && strings.TrimSpace(rawHTML) != "" {
			cleanHTML := utils.SanitizeRichHTML(rawHTML)
			qMap["content_html"] = cleanHTML
			if txt, _ := qMap["text"].(string); strings.TrimSpace(txt) == "" {
				plain := utils.StripHTMLToPlainText(cleanHTML)
				if plain == "" {
					plain = fmt.Sprintf("Question %d", idx+1)
				}
				qMap["text"] = plain
			}
		}
		if expHTML, ok := qMap["explanation_html"].(string); ok && strings.TrimSpace(expHTML) != "" {
			cleanExp := utils.SanitizeRichHTML(expHTML)
			qMap["explanation_html"] = cleanExp
			if expTxt, _ := qMap["explanation"].(string); strings.TrimSpace(expTxt) == "" {
				qMap["explanation"] = utils.StripHTMLToPlainText(cleanExp)
			}
		}
		if opts, ok := qMap["options"].([]any); ok {
			for oIdx, opt := range opts {
				optMap, ok := opt.(map[string]any)
				if !ok {
					continue
				}
				if optHTML, ok := optMap["html"].(string); ok && strings.TrimSpace(optHTML) != "" {
					cleanOptHTML := utils.SanitizeRichHTML(optHTML)
					optMap["html"] = cleanOptHTML
					if optTxt, _ := optMap["option"].(string); strings.TrimSpace(optTxt) == "" {
						optPlain := utils.StripHTMLToPlainText(cleanOptHTML)
						if optPlain == "" {
							optPlain = fmt.Sprintf("Option %d", oIdx+1)
						}
						optMap["option"] = optPlain
					}
				}
			}
		}
	}

	settings := utils.ExtractQuizSettings(reqBody.QuizJson)
	reqBody.QuizJson["settings"] = utils.SettingsToMap(settings)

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
	utils.RecordAudit(user, "quiz.create", "quiz_event", newQuizEvent.ID, map[string]any{
		"channel_code": channelCode,
	})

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

	settings := utils.ExtractQuizSettings(quizJson)
	isPrivileged := user.UserType == "admin" || quizEvent.UserID == user.ID
	if !isPrivileged && !(quizEvent.Status == "completed" && settings.AllowStudentReview && settings.ShowCorrectAnswers) {
		quizJson = utils.SanitizeQuizForStudent(quizJson)
	}

	var roomActive bool
	var quizStarted bool
	var quizPaused bool
	var remainingMs int64
	var pauseReason string
	var startMs, endMs int64
	if quizEvent.ChannelCode != nil {
		if room, exists := socManager.GetManager().GetRoom(*quizEvent.ChannelCode); exists && room != nil {
			roomActive = true
			quizStarted = room.StartQuiz.Load()
			quizPaused, remainingMs, _, pauseReason = room.GetPauseState()
			startMs, endMs = room.GetTimeBounds()
		}
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_event":   quizEvent,
		"quiz_json":    quizJson,
		"settings":     settings,
		"room_active":  roomActive,
		"quiz_started": quizStarted,
		"quiz_paused":  quizPaused,
		"remaining_ms": remainingMs,
		"pause_reason": pauseReason,
		"start_time":   startMs,
		"end_time":     endMs,
	})
}

func UpdateQuizSettings(w http.ResponseWriter, r *http.Request) {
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
		utils.WriteError(w, http.StatusForbidden, "Forbidden: only the host or admin can change quiz settings")
		return
	}

	var req struct {
		AllowStudentReview *bool `json:"allow_student_review"`
		ShowCorrectAnswers *bool `json:"show_correct_answers"`
		ShowExplanations   *bool `json:"show_explanations"`
		ShowLeaderboard    *bool `json:"show_leaderboard"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to read quiz configuration")
		return
	}

	settings := utils.ExtractQuizSettings(quizJson)
	if req.AllowStudentReview != nil {
		settings.AllowStudentReview = *req.AllowStudentReview
	}
	if req.ShowCorrectAnswers != nil {
		settings.ShowCorrectAnswers = *req.ShowCorrectAnswers
	}
	if req.ShowExplanations != nil {
		settings.ShowExplanations = *req.ShowExplanations
	}
	if req.ShowLeaderboard != nil {
		settings.ShowLeaderboard = *req.ShowLeaderboard
	}

	quizJson["settings"] = utils.SettingsToMap(settings)
	if _, err := quizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to persist quiz settings")
		return
	}

	utils.RecordAudit(user, "quiz.update_settings", "quiz_event", quizEvent.ID, utils.SettingsToMap(settings))

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_id":  quizEvent.ID,
		"settings": settings,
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
	quizJson, jsonErr := quizEvent.GetQuizJsonFileMap()
	settings := utils.DefaultQuizSettings()
	questionMeta := make(map[int]map[string]any)
	if jsonErr == nil {
		settings = utils.ExtractQuizSettings(quizJson)
		if qs, ok := quizJson["questions"].([]any); ok {
			for idx, q := range qs {
				if qm, ok := q.(map[string]any); ok {
					if pts, ok := qm["points"].(float64); ok {
						totalPossiblePoints += int(pts)
					}
					qID := idx + 1
					if idVal, ok := qm["id"].(float64); ok && idVal > 0 {
						qID = int(idVal)
					}
					questionMeta[qID] = qm
				}
			}
		}
	}

	isPrivileged := user.UserType == "admin" || quizEvent.UserID == user.ID
	allowReview := isPrivileged || settings.AllowStudentReview
	showAnswers := isPrivileged || settings.ShowCorrectAnswers
	showExplanations := isPrivileged || settings.ShowExplanations
	showLeaderboard := isPrivileged || settings.ShowLeaderboard

	targetStudentID := user.ID
	if isPrivileged {
		if rawSID := strings.TrimSpace(r.URL.Query().Get("student_id")); rawSID != "" {
			if parsedSID, err := strconv.Atoi(rawSID); err == nil && parsedSID > 0 {
				targetStudentID = uint(parsedSID)
			}
		}
	}

	totalParticipants := len(leaderboard)

	var myReview []map[string]any
	if allowReview {
		for _, entry := range leaderboard {
			if entry.UserID != targetStudentID {
				continue
			}
			rawAnswersMap, _ := entry.ExtraInfoJson["answers"].(map[string]any)
			if breakdown, ok := entry.ExtraInfoJson["question_breakdown"].([]any); ok {
				myReview = make([]map[string]any, 0, len(breakdown))
				for _, rawItem := range breakdown {
					item, ok := rawItem.(map[string]any)
					if !ok {
						continue
					}
					qIDFloat, _ := item["question_id"].(float64)
					qID := int(qIDFloat)
					qMeta := questionMeta[qID]

					studentAnswer := item["student_answer"]
					if studentAnswer == nil && rawAnswersMap != nil {
						if ansObj, ok := rawAnswersMap[strconv.Itoa(qID)].(map[string]any); ok {
							studentAnswer = ansObj["answer"]
						}
					}

					unanswered := false
					if unVal, hasUn := item["unanswered"].(bool); hasUn {
						unanswered = unVal
					} else {
						unanswered = studentAnswer == nil
						if !unanswered {
							if sArr, ok := studentAnswer.([]any); ok && len(sArr) == 0 {
								unanswered = true
							} else if sStrArr, ok := studentAnswer.([]string); ok && len(sStrArr) == 0 {
								unanswered = true
							} else if strVal, ok := studentAnswer.(string); ok && strings.TrimSpace(strVal) == "" {
								unanswered = true
							}
						}
					}

					qType := strings.TrimSpace(strings.ToLower(fmt.Sprint(item["type"])))
					if qType == "" && qMeta != nil {
						qType = strings.TrimSpace(strings.ToLower(fmt.Sprint(qMeta["type"])))
					}

					correctAnswer := item["correct_answer"]
					if correctAnswer == nil && qMeta != nil {
						if qType == "numeric" {
							correctAnswer = qMeta["correct_answer"]
						} else if opts, ok := qMeta["options"].([]any); ok {
							correctList := make([]string, 0)
							for _, rawOpt := range opts {
								if optMap, ok := rawOpt.(map[string]any); ok {
									if isCorr, _ := optMap["correct"].(bool); isCorr {
										if txt, ok := optMap["option"].(string); ok && strings.TrimSpace(txt) != "" {
											correctList = append(correctList, txt)
										}
									}
								}
							}
							if len(correctList) > 0 {
								correctAnswer = correctList
							}
						}
					}

					reviewRow := map[string]any{
						"question_id":     qID,
						"text":            item["text"],
						"type":            item["type"],
						"correct":         item["correct"],
						"unanswered":      unanswered,
						"points_earned":   item["points_earned"],
						"points_possible": item["points_possible"],
						"student_answer":  studentAnswer,
						"time_taken_sec":  item["time_taken_sec"],
					}
					if qMeta != nil {
						if htmlPrompt, ok := qMeta["content_html"].(string); ok && htmlPrompt != "" {
							reviewRow["content_html"] = htmlPrompt
						}
						if opts, ok := qMeta["options"].([]any); ok {
							sanitizedOpts := make([]map[string]any, 0, len(opts))
							for _, rawOpt := range opts {
								if optMap, ok := rawOpt.(map[string]any); ok {
									copiedOpt := map[string]any{
										"option": optMap["option"],
									}
									if optHTML, ok := optMap["html"].(string); ok && optHTML != "" {
										copiedOpt["html"] = optHTML
									}
									if showAnswers {
										copiedOpt["correct"] = optMap["correct"]
									}
									sanitizedOpts = append(sanitizedOpts, copiedOpt)
								}
							}
							reviewRow["options"] = sanitizedOpts
						}
						if showExplanations {
							if exp, ok := qMeta["explanation"].(string); ok && exp != "" {
								reviewRow["explanation"] = exp
							}
							if expHTML, ok := qMeta["explanation_html"].(string); ok && expHTML != "" {
								reviewRow["explanation_html"] = expHTML
							}
						}
					}
					if showAnswers {
						reviewRow["correct_answer"] = correctAnswer
					}
					myReview = append(myReview, reviewRow)
				}
			}
			break
		}
	}

	if !isPrivileged {
		filtered := make([]utils.LeaderboardEntry, 0, len(leaderboard))
		for _, entry := range leaderboard {
			if entry.ExtraInfoJson != nil {
				delete(entry.ExtraInfoJson, "answers")
				delete(entry.ExtraInfoJson, "question_breakdown")
			}
			if showLeaderboard || entry.UserID == user.ID {
				filtered = append(filtered, entry)
			}
		}
		leaderboard = filtered
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_event":            quizEvent,
		"leaderboard":           leaderboard,
		"total_participants":    totalParticipants,
		"average_score":         avgScore,
		"highest_score":         highestScore,
		"total_possible_points": totalPossiblePoints,
		"question_stats":        questionStats,
		"settings":              settings,
		"review_allowed":        allowReview,
		"show_correct_answers":  showAnswers,
		"show_explanations":     showExplanations,
		"show_leaderboard":      showLeaderboard,
		"my_review":             myReview,
	})
}
