package api

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/utils"
)

func generateChannelCode() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func parseOptionalScheduledAt(raw string) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return &t
		}
	}
	return nil
}

func sanitizeAndNormalizeQuizJSON(quizJson map[string]any, status string) (int, error) {
	if quizJson == nil {
		return http.StatusBadRequest, fmt.Errorf("quiz_json is required")
	}
	questions, ok := quizJson["questions"].([]any)
	if !ok || len(questions) == 0 {
		return http.StatusBadRequest, fmt.Errorf("quiz_json.questions must be a non-empty array")
	}
	dur, ok := quizJson["duration"].(float64)
	if !ok || dur <= 0 {
		return http.StatusBadRequest, fmt.Errorf("quiz_json.duration must be a positive number (seconds)")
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

	settings := utils.ExtractQuizSettings(quizJson)
	quizJson["settings"] = utils.SettingsToMap(settings)
	quizJson["status"] = status
	return http.StatusOK, nil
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
		QuizEventName    string         `json:"quiz_event_name"`
		Status           string         `json:"status"`
		Course           string         `json:"course"`
		Tags             string         `json:"tags"`
		AccessPasscode   string         `json:"access_passcode"`
		ScheduledStartAt string         `json:"scheduled_start_at"`
		QuizJson         map[string]any `json:"quiz_json"`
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

	targetStatus := strings.TrimSpace(strings.ToLower(reqBody.Status))
	if targetStatus == "" {
		if jSt, ok := reqBody.QuizJson["status"].(string); ok {
			targetStatus = strings.TrimSpace(strings.ToLower(jSt))
		}
	}
	if targetStatus != "draft" {
		targetStatus = "pending"
	}

	if code, valErr := sanitizeAndNormalizeQuizJSON(reqBody.QuizJson, targetStatus); valErr != nil {
		utils.WriteError(w, code, valErr.Error())
		return
	}

	var channelPtr *string
	channelCode := ""
	if targetStatus != "draft" {
		channelCode = generateChannelCode()
		channelPtr = &channelCode
	}

	newQuizEvent := models.QuizEvent{
		QuizEventName:    reqBody.QuizEventName,
		ChannelCode:      channelPtr,
		Status:           targetStatus,
		Course:           strings.TrimSpace(reqBody.Course),
		Tags:             strings.TrimSpace(reqBody.Tags),
		AccessPasscode:   strings.TrimSpace(reqBody.AccessPasscode),
		ScheduledStartAt: parseOptionalScheduledAt(reqBody.ScheduledStartAt),
		UserID:           user.ID,
	}

	if _, err := newQuizEvent.SetQuizJsonFileMap(reqBody.QuizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Internal json file writing error: "+err.Error())
		return
	}

	if err := db.DB.Create(&newQuizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to create QuizEvent: "+err.Error())
		return
	}

	wsURL := ""
	msg := "Quiz saved as draft. Edit and publish when ready to open a host room."
	if targetStatus != "draft" && channelCode != "" {
		socManager.GetManager().CreateRoom(newQuizEvent.ID, channelCode, user.ID)
		wsURL = utils.BuildWebSocketURL(r, channelCode)
		msg = "Room created. Join as host and start the quiz event when ready."
	}

	utils.RecordAudit(user, "quiz.create", "quiz_event", newQuizEvent.ID, map[string]any{
		"status":       targetStatus,
		"channel_code": channelCode,
		"course":       newQuizEvent.Course,
	})

	utils.WriteJSON(w, http.StatusCreated, map[string]any{
		"channel_code":  channelCode,
		"status":        targetStatus,
		"quiz_event":    newQuizEvent,
		"websocket_url": wsURL,
		"message":       msg,
	})
	if utils.VerboseLogsEnabled() {
		log.Printf("Created quiz event %d (status=%s, channel=%s)", newQuizEvent.ID, targetStatus, channelCode)
	}
}

func UpdateQuizEventFull(w http.ResponseWriter, r *http.Request) {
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
	if err := db.DB.First(&quizEvent, quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}
	if quizEvent.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you did not create this event")
		return
	}
	if quizEvent.Status != "draft" && quizEvent.Status != "pending" {
		utils.WriteError(w, http.StatusBadRequest, "Only draft or pending quizzes can be edited")
		return
	}

	var reqBody struct {
		QuizEventName    string         `json:"quiz_event_name"`
		Status           string         `json:"status"`
		Publish          bool           `json:"publish"`
		Course           string         `json:"course"`
		Tags             string         `json:"tags"`
		AccessPasscode   string         `json:"access_passcode"`
		ScheduledStartAt string         `json:"scheduled_start_at"`
		QuizJson         map[string]any `json:"quiz_json"`
	}
	if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if strings.TrimSpace(reqBody.QuizEventName) != "" {
		quizEvent.QuizEventName = strings.TrimSpace(reqBody.QuizEventName)
	}
	quizEvent.Course = strings.TrimSpace(reqBody.Course)
	quizEvent.Tags = strings.TrimSpace(reqBody.Tags)
	quizEvent.AccessPasscode = strings.TrimSpace(reqBody.AccessPasscode)
	quizEvent.ScheduledStartAt = parseOptionalScheduledAt(reqBody.ScheduledStartAt)

	targetStatus := quizEvent.Status
	if reqBody.Publish || strings.EqualFold(strings.TrimSpace(reqBody.Status), "pending") {
		targetStatus = "pending"
	} else if strings.EqualFold(strings.TrimSpace(reqBody.Status), "draft") && quizEvent.Status == "draft" {
		targetStatus = "draft"
	}

	if code, valErr := sanitizeAndNormalizeQuizJSON(reqBody.QuizJson, targetStatus); valErr != nil {
		utils.WriteError(w, code, valErr.Error())
		return
	}

	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}
	if targetStatus == "pending" && channelCode == "" {
		channelCode = generateChannelCode()
		quizEvent.ChannelCode = &channelCode
	}

	quizEvent.Status = targetStatus
	if _, err := quizEvent.SetQuizJsonFileMap(reqBody.QuizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed updating quiz JSON: "+err.Error())
		return
	}
	if err := db.DB.Save(&quizEvent).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed updating quiz event")
		return
	}
	utils.InvalidateQuizCache(quizEvent.ID, channelCode)

	if targetStatus == "pending" && channelCode != "" {
		if _, exists := socManager.GetManager().GetRoom(channelCode); !exists {
			socManager.GetManager().CreateRoom(quizEvent.ID, channelCode, quizEvent.UserID)
		}
	}

	utils.RecordAudit(user, "quiz.update_full", "quiz_event", quizEvent.ID, map[string]any{
		"status": targetStatus,
	})

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"channel_code": channelCode,
		"status":       targetStatus,
		"quiz_event":   quizEvent,
	})
}

func CloneQuizEvent(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}
	if user.UserType != "teacher" && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	var src models.QuizEvent
	if err := db.DB.First(&src, quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Source quiz not found")
		return
	}
	if src.UserID != user.ID && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: you do not own this quiz")
		return
	}

	srcJson, err := src.GetQuizJsonFileMap()
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to read source quiz JSON")
		return
	}

	raw, _ := json.Marshal(srcJson)
	var clonedJson map[string]any
	_ = json.Unmarshal(raw, &clonedJson)
	delete(clonedJson, "event_start_time")
	delete(clonedJson, "event_end_time")
	delete(clonedJson, "total_paused_ms")
	clonedJson["status"] = "pending"

	channelCode := generateChannelCode()
	cloned := models.QuizEvent{
		QuizEventName:  src.QuizEventName + " (Copy)",
		ChannelCode:    &channelCode,
		Status:         "pending",
		Course:         src.Course,
		Tags:           src.Tags,
		AccessPasscode: src.AccessPasscode,
		UserID:         user.ID,
	}

	if _, err := cloned.SetQuizJsonFileMap(clonedJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to write cloned quiz JSON")
		return
	}
	if err := db.DB.Create(&cloned).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to save cloned quiz")
		return
	}

	socManager.GetManager().CreateRoom(cloned.ID, channelCode, user.ID)
	utils.RecordAudit(user, "quiz.clone", "quiz_event", cloned.ID, map[string]any{
		"source_quiz_id": src.ID,
		"channel_code":   channelCode,
	})

	utils.WriteJSON(w, http.StatusCreated, map[string]any{
		"channel_code": channelCode,
		"status":       "cloned",
		"quiz_event":   cloned,
	})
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
			"id":                 q.ID,
			"created_at":         q.CreatedAt,
			"quiz_event_name":    q.QuizEventName,
			"channel_code":       q.ChannelCode,
			"status":             quizStatus,
			"course":             q.Course,
			"tags":               q.Tags,
			"scheduled_start_at": q.ScheduledStartAt,
			"has_passcode":       strings.TrimSpace(q.AccessPasscode) != "",
			"access_passcode":    q.AccessPasscode,
			"user_id":            q.UserID,
			"question_count":     qCount,
			"duration":           duration,
			"result_count":       len(q.EventResults),
			"room_active":        roomActive,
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

	quizID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || quizID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid quiz ID")
		return
	}

	cached, qStatus, qErr := utils.GetCachedQuizByID(uint(quizID))
	if qErr != nil || cached == nil {
		if qStatus == http.StatusInternalServerError {
			utils.WriteError(w, http.StatusInternalServerError, "Failed to read quiz data")
		} else {
			utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		}
		return
	}

	quizEvent := cached.QuizEvent
	settings := cached.Settings
	isPrivileged := user.UserType == "admin" || quizEvent.UserID == user.ID
	quizJsonPayload := cached.RawQuizJSON
	if !isPrivileged && !(quizEvent.Status == "completed" && settings.AllowStudentReview && settings.ShowCorrectAnswers) {
		quizJsonPayload = cached.SanitizedStudentJSON
	}

	var roomActive bool
	var quizStarted bool
	var quizPaused bool
	var remainingMs int64
	var pauseReason string
	var startMs, endMs int64
	var currentQuestionIdx int
	if quizEvent.ChannelCode != nil {
		if room, exists := socManager.GetManager().GetRoom(*quizEvent.ChannelCode); exists && room != nil {
			roomActive = true
			quizStarted = room.StartQuiz.Load()
			quizPaused, remainingMs, _, pauseReason = room.GetPauseState()
			startMs, endMs = room.GetTimeBounds()
			currentQuestionIdx = room.GetCurrentQuestion()
		}
	}

	hasPasscode := cached.HasPasscode
	if !isPrivileged {
		quizEvent.AccessPasscode = ""
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"quiz_event":             quizEvent,
		"quiz_json":              quizJsonPayload,
		"settings":               settings,
		"has_passcode":           hasPasscode,
		"room_active":            roomActive,
		"quiz_started":           quizStarted,
		"quiz_paused":            quizPaused,
		"remaining_ms":           remainingMs,
		"pause_reason":           pauseReason,
		"start_time":             startMs,
		"end_time":               endMs,
		"current_question_index": currentQuestionIdx,
	})
}

func UpdateQuizSettings(w http.ResponseWriter, r *http.Request) {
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
	if err := db.DB.First(&quizEvent, quizID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Quiz not found")
		return
	}

	if user.UserType != "admin" && quizEvent.UserID != user.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: only the host or admin can change quiz settings")
		return
	}

	var req struct {
		AllowStudentReview *bool   `json:"allow_student_review"`
		ShowCorrectAnswers *bool   `json:"show_correct_answers"`
		ShowExplanations   *bool   `json:"show_explanations"`
		ShowLeaderboard    *bool   `json:"show_leaderboard"`
		ShuffleQuestions   *bool   `json:"shuffle_questions"`
		ShuffleOptions     *bool   `json:"shuffle_options"`
		TrackTabSwitches   *bool   `json:"track_tab_switches"`
		DisableCopyPaste   *bool   `json:"disable_copy_paste"`
		PacingMode         *string `json:"pacing_mode"`
		PerQuestionSeconds *int    `json:"per_question_seconds"`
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
	if req.ShuffleQuestions != nil {
		settings.ShuffleQuestions = *req.ShuffleQuestions
	}
	if req.ShuffleOptions != nil {
		settings.ShuffleOptions = *req.ShuffleOptions
	}
	if req.TrackTabSwitches != nil {
		settings.TrackTabSwitches = *req.TrackTabSwitches
	}
	if req.DisableCopyPaste != nil {
		settings.DisableCopyPaste = *req.DisableCopyPaste
	}
	if req.PacingMode != nil {
		mode := strings.TrimSpace(strings.ToLower(*req.PacingMode))
		if mode == "host_paced" {
			settings.PacingMode = "host_paced"
		} else {
			settings.PacingMode = "self_paced"
		}
	}
	if req.PerQuestionSeconds != nil && *req.PerQuestionSeconds >= 0 {
		settings.PerQuestionSeconds = *req.PerQuestionSeconds
	}

	quizJson["settings"] = utils.SettingsToMap(settings)
	if _, err := quizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to persist quiz settings")
		return
	}
	cc := ""
	if quizEvent.ChannelCode != nil {
		cc = *quizEvent.ChannelCode
	}
	utils.InvalidateQuizCache(quizEvent.ID, cc)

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

	quizID, err := strconv.Atoi(r.PathValue("id"))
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
	timeSums := make(map[int]float64)
	timeCounts := make(map[int]int)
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
						"question_id":         qID,
						"text":                m["text"],
						"type":                m["type"],
						"correct":             0,
						"attempts":            0,
						"option_distribution": make(map[string]int),
					}
					questionStats[qID] = stat
				}
				stat["attempts"] = stat["attempts"].(int) + 1
				if c, ok := m["correct"].(bool); ok && c {
					stat["correct"] = stat["correct"].(int) + 1
				}
				if t, ok := m["time_taken_sec"].(float64); ok && t > 0 {
					timeSums[qID] += t
					timeCounts[qID]++
				}
				dist := stat["option_distribution"].(map[string]int)
				if un, _ := m["unanswered"].(bool); un {
					dist["Unanswered"]++
				} else if ans := m["student_answer"]; ans != nil {
					switch v := ans.(type) {
					case []any:
						for _, ch := range v {
							label := strings.TrimSpace(fmt.Sprint(ch))
							if label != "" {
								dist[label]++
							}
						}
					case string:
						label := strings.TrimSpace(v)
						if label != "" {
							dist[label]++
						}
					default:
						dist[fmt.Sprint(v)]++
					}
				}
			}
		}
	}

	for qID, stat := range questionStats {
		att := stat["attempts"].(int)
		corr := stat["correct"].(int)
		diff := 0.0
		if att > 0 {
			diff = math.Round((float64(corr)/float64(att))*1000) / 1000
		}
		avgT := 0.0
		if cnt := timeCounts[qID]; cnt > 0 {
			avgT = math.Round((timeSums[qID]/float64(cnt))*100) / 100
		}
		stat["difficulty_index"] = diff
		stat["avg_time_sec"] = avgT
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
