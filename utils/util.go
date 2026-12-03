package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"net/smtp"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"

	"github.com/golang-jwt/jwt/v5"
	"github.com/microcosm-cc/bluemonday"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type QuizSettings struct {
	AllowStudentReview bool   `json:"allow_student_review"`
	ShowCorrectAnswers bool   `json:"show_correct_answers"`
	ShowExplanations   bool   `json:"show_explanations"`
	ShowLeaderboard    bool   `json:"show_leaderboard"`
	ShuffleQuestions   bool   `json:"shuffle_questions"`
	ShuffleOptions     bool   `json:"shuffle_options"`
	TrackTabSwitches   bool   `json:"track_tab_switches"`
	DisableCopyPaste   bool   `json:"disable_copy_paste"`
	PacingMode         string `json:"pacing_mode"`
	PerQuestionSeconds int    `json:"per_question_seconds"`
}

func DefaultQuizSettings() QuizSettings {
	return QuizSettings{
		AllowStudentReview: false,
		ShowCorrectAnswers: true,
		ShowExplanations:   true,
		ShowLeaderboard:    true,
		ShuffleQuestions:   false,
		ShuffleOptions:     false,
		TrackTabSwitches:   false,
		DisableCopyPaste:   false,
		PacingMode:         "self_paced",
		PerQuestionSeconds: 0,
	}
}

func ExtractQuizSettings(quizData map[string]any) QuizSettings {
	settings := DefaultQuizSettings()
	if quizData == nil {
		return settings
	}
	raw, ok := quizData["settings"].(map[string]any)
	if !ok {
		return settings
	}
	if b, ok := raw["allow_student_review"].(bool); ok {
		settings.AllowStudentReview = b
	}
	if b, ok := raw["show_correct_answers"].(bool); ok {
		settings.ShowCorrectAnswers = b
	}
	if b, ok := raw["show_explanations"].(bool); ok {
		settings.ShowExplanations = b
	}
	if b, ok := raw["show_leaderboard"].(bool); ok {
		settings.ShowLeaderboard = b
	}
	if b, ok := raw["shuffle_questions"].(bool); ok {
		settings.ShuffleQuestions = b
	}
	if b, ok := raw["shuffle_options"].(bool); ok {
		settings.ShuffleOptions = b
	}
	if b, ok := raw["track_tab_switches"].(bool); ok {
		settings.TrackTabSwitches = b
	}
	if b, ok := raw["disable_copy_paste"].(bool); ok {
		settings.DisableCopyPaste = b
	}
	if p, ok := raw["pacing_mode"].(string); ok {
		p = strings.TrimSpace(strings.ToLower(p))
		if p == "host_paced" {
			settings.PacingMode = "host_paced"
		} else {
			settings.PacingMode = "self_paced"
		}
	}
	if pqs, ok := toInt(raw["per_question_seconds"]); ok && pqs >= 0 {
		settings.PerQuestionSeconds = pqs
	}
	return settings
}

func SettingsToMap(s QuizSettings) map[string]any {
	mode := s.PacingMode
	if mode != "host_paced" {
		mode = "self_paced"
	}
	return map[string]any{
		"allow_student_review": s.AllowStudentReview,
		"show_correct_answers": s.ShowCorrectAnswers,
		"show_explanations":    s.ShowExplanations,
		"show_leaderboard":     s.ShowLeaderboard,
		"shuffle_questions":    s.ShuffleQuestions,
		"shuffle_options":      s.ShuffleOptions,
		"track_tab_switches":   s.TrackTabSwitches,
		"disable_copy_paste":   s.DisableCopyPaste,
		"pacing_mode":          mode,
		"per_question_seconds": s.PerQuestionSeconds,
	}
}

var (
	richHTMLPolicy   = buildRichHTMLPolicy()
	strictTextPolicy = bluemonday.StrictPolicy()
)

func buildRichHTMLPolicy() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowURLSchemes("http", "https")
	p.AllowRelativeURLs(true)
	p.AllowElements(
		"p", "br", "h1", "h2", "h3", "h4", "h5", "h6",
		"strong", "b", "em", "i", "u", "s", "sub", "sup",
		"ul", "ol", "li", "blockquote", "pre", "code",
		"span", "div", "table", "thead", "tbody", "tr", "th", "td",
		"hr", "a", "img", "audio", "video", "source", "iframe",
		"figure", "figcaption", "mark",
	)
	p.AllowAttrs("class").Globally()
	p.AllowStyles("color", "background-color", "text-align", "width", "max-width", "height").Globally()

	p.AllowAttrs("href", "target", "rel").OnElements("a")
	p.RequireNoFollowOnLinks(true)

	p.AllowAttrs("src", "alt", "title", "width", "height").OnElements("img")
	p.AllowAttrs("src", "controls", "preload", "title", "data-max-plays", "data-media-kind", "data-width", "data-caption").OnElements("audio")
	p.AllowAttrs("src", "controls", "preload", "width", "height", "poster", "title", "data-media-kind", "data-width", "data-caption").OnElements("video")
	p.AllowAttrs("src", "type").OnElements("source")
	p.AllowAttrs("width", "height", "title", "allowfullscreen", "frameborder", "allow").OnElements("iframe")
	p.AllowAttrs("src").Matching(
		regexp.MustCompile(`^(/media/[a-zA-Z0-9_-]+|https://(www\.youtube\.com/embed/|www\.youtube-nocookie\.com/embed/|player\.vimeo\.com/video/)[^\s"'<>]+)$`),
	).OnElements("iframe")
	p.AllowAttrs("colspan", "rowspan").OnElements("td", "th")
	p.AllowAttrs(
		"src", "title", "data-type", "data-latex", "data-display",
		"data-src", "data-kind", "data-media-kind", "data-title",
		"data-width", "data-caption", "data-max-plays",
	).OnElements("span", "div")

	return p
}

func SanitizeRichHTML(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return richHTMLPolicy.Sanitize(trimmed)
}

func StripHTMLToPlainText(raw string) string {
	stripped := strictTextPolicy.Sanitize(raw)
	unescaped := html.UnescapeString(stripped)
	return strings.TrimSpace(strings.Join(strings.Fields(unescaped), " "))
}

func RecordAudit(actor *models.User, action, targetType string, targetID uint, details map[string]any) {
	if db.DB == nil {
		return
	}
	var actorID uint
	actorEmail := ""
	if actor != nil {
		actorID = actor.ID
		actorEmail = actor.Email
	}
	var detailsPtr *datatypes.JSON
	if len(details) > 0 {
		if raw, err := json.Marshal(details); err == nil {
			j := datatypes.JSON(raw)
			detailsPtr = &j
		}
	}
	entry := models.AuditLog{
		ActorID:     actorID,
		ActorEmail:  actorEmail,
		Action:      action,
		TargetType:  targetType,
		TargetID:    targetID,
		DetailsJSON: detailsPtr,
	}
	if err := db.DB.Create(&entry).Error; err != nil {
		log.Printf("Warning: failed to write audit log (%s): %v", action, err)
	}
}

func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("Error writing JSON response: %v", err)
	}
}

func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]string{
		"error":   message,
		"message": message,
	})
}

func GetServerBindAddr() string {
	domain := strings.TrimSpace(os.Getenv("DOMAIN"))
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	return fmt.Sprintf("%s:%s", domain, port)
}

func GetServerBaseUrl() string {
	return GetServerBindAddr()
}

func BuildWebSocketURL(r *http.Request, channelCode string) string {
	scheme := "ws"
	if r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "wss"
	}

	host := ""
	if r != nil {
		host = strings.TrimSpace(r.Host)
	}
	if host == "" || strings.HasPrefix(host, "0.0.0.0") {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			port = "8080"
		}
		domain := strings.TrimSpace(os.Getenv("DOMAIN"))
		if domain == "" || domain == "0.0.0.0" {
			domain = "localhost"
		}
		host = fmt.Sprintf("%s:%s", domain, port)
	}

	return fmt.Sprintf("%s://%s/ws?channel_code=%s", scheme, host, channelCode)
}

func GenerateOTPEmail(otp string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
	<title>Your OTP for Verification</title>
	<style>
		body { font-family: Arial, sans-serif; background-color: #f4f4f4; margin: 0; padding: 0; }
		.container { max-width: 600px; margin: 20px auto; padding: 20px; background-color: #ffffff; border-radius: 10px; box-shadow: 0px 0px 10px rgba(0, 0, 0, 0.1); }
		h1 { color: #333333; text-align: center; }
		p { color: #666666; line-height: 1.6; }
		.otp { font-size: 24px; font-weight: bold; text-align: center; color: #007bff; margin: 20px 0; padding: 10px; background-color: #f0f8ff; border-radius: 5px; }
		.note { font-size: 14px; color: #999999; text-align: center; margin-top: 20px; }
	</style>
</head>
<body>
	<div class="container">
		<h1>Your One-Time Password (OTP)</h1>
		<p>Hello,</p>
		<p>You have requested a one-time password for identity verification. Please use the following OTP to complete your action:</p>
		<div class="otp">%s</div>
		<p>This OTP is valid for a limited time. Please do not share this OTP with anyone.</p>
		<p>If you didn't request this OTP, please ignore this email or contact our support team if you have any concerns.</p>
		<p class="note">This is an automated message. Please do not reply to this email.</p>
	</div>
</body>
</html>`, otp)
}

func SendOtpEmail(toEmail string, otp string, subject string) error {
	from := os.Getenv("EMAIL_FROM")
	password := os.Getenv("EMAIL_PASSWORD")
	host := os.Getenv("EMAIL_HOST")
	port := os.Getenv("EMAIL_PORT")

	auth := smtp.PlainAuth("", from, password, host)
	htmlBody := GenerateOTPEmail(otp)

	message := []byte("MIME-version: 1.0;\r\n" +
		"Content-Type: text/html; charset=\"UTF-8\";\r\n" +
		"Subject: " + subject + "\r\n" +
		"To: " + toEmail + "\r\n\r\n" +
		htmlBody + "\r\n")

	address := host + ":" + port
	return smtp.SendMail(address, auth, from, []string{toEmail}, message)
}

func AuthorizeToken(tokenStr string) (*models.User, int, error) {
	tokenStr = strings.TrimSpace(tokenStr)
	if tokenStr == "" {
		return nil, http.StatusUnauthorized, errors.New("missing authentication token")
	}

	if cachedUser, ok := lookupCachedTokenAndUser(tokenStr); ok {
		return cachedUser, http.StatusOK, nil
	}

	secret := GetSecretKeyBytes()
	if len(secret) == 0 {
		return nil, http.StatusInternalServerError, errors.New("server SECRET_KEY is not configured")
	}

	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return secret, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))

	if err != nil || !token.Valid {
		return nil, http.StatusUnauthorized, errors.New("invalid token")
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, http.StatusUnauthorized, errors.New("invalid token claims")
	}

	userIDFloat, ok := claims["id"].(float64)
	if !ok {
		return nil, http.StatusUnauthorized, errors.New("user ID not found in token")
	}
	userID := uint(userIDFloat)

	var expNs int64
	if expFloat, ok := claims["exp"].(float64); ok && expFloat > 0 {
		expNs = int64(expFloat) * int64(time.Second)
	}

	var user models.User
	if err := db.DB.Preload("UserDetails").First(&user, userID).Error; err != nil {
		return nil, http.StatusUnauthorized, errors.New("user not found")
	}

	storeCachedTokenAndUser(tokenStr, user, expNs)
	return &user, http.StatusOK, nil
}

func AuthorizeUser(r *http.Request) (*models.User, int, error) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" || !strings.HasPrefix(authHeader, "Bearer ") {
		return nil, http.StatusUnauthorized, errors.New("missing or invalid Authorization header")
	}
	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	return AuthorizeToken(tokenStr)
}

func ReadFileToMap(filename string) (map[string]any, error) {
	fileData, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	var data map[string]any
	if err := json.Unmarshal(fileData, &data); err != nil {
		return nil, err
	}
	return data, nil
}

func WriteMapToFile(filename string, data map[string]any) error {
	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filename, jsonData, 0644)
}

func SanitizeQuizForStudent(quizData map[string]any) map[string]any {
	if quizData == nil {
		return nil
	}
	raw, err := json.Marshal(quizData)
	if err != nil {
		return map[string]any{}
	}
	var copyData map[string]any
	if err := json.Unmarshal(raw, &copyData); err != nil {
		return map[string]any{}
	}

	if questions, ok := copyData["questions"].([]any); ok {
		for _, q := range questions {
			qMap, ok := q.(map[string]any)
			if !ok {
				continue
			}
			delete(qMap, "correct_answer")
			delete(qMap, "accepted_answers")
			delete(qMap, "tolerance")
			delete(qMap, "explanation")
			delete(qMap, "explanation_html")
			if opts, ok := qMap["options"].([]any); ok {
				for _, opt := range opts {
					if optMap, ok := opt.(map[string]any); ok {
						delete(optMap, "correct")
					}
				}
			}
		}
	}

	return copyData
}

/* ######################################## SOCKET & SCORING UTILS ######################################## */

type QuizAnswer struct {
	QuestionID int   `json:"question_id"`
	Answer     any   `json:"answer"`
	Timestamp  int64 `json:"timestamp"`
}

const numSessionShards = 64

type sessionShard struct {
	mu      sync.RWMutex
	answers map[uint]map[int]QuizAnswer // userID -> questionID -> answer
}

type QuizSession struct {
	shards [numSessionShards]sessionShard
}

func newQuizSession() *QuizSession {
	qs := &QuizSession{}
	for i := 0; i < numSessionShards; i++ {
		qs.shards[i].answers = make(map[uint]map[int]QuizAnswer)
	}
	return qs
}

const numSessionRoomShards = 64

type sessionRoomShard struct {
	mu       sync.RWMutex
	sessions map[uint]*QuizSession
}

type SessionStore struct {
	shards [numSessionRoomShards]sessionRoomShard
}

func NewSessionStore() *SessionStore {
	s := &SessionStore{}
	for i := 0; i < numSessionRoomShards; i++ {
		s.shards[i].sessions = make(map[uint]*QuizSession)
	}
	return s
}

func (s *SessionStore) getOrCreateSession(quizEventID uint) *QuizSession {
	rs := &s.shards[quizEventID&(numSessionRoomShards-1)]
	rs.mu.RLock()
	session, exists := rs.sessions[quizEventID]
	rs.mu.RUnlock()
	if exists && session != nil {
		return session
	}

	rs.mu.Lock()
	session, exists = rs.sessions[quizEventID]
	if !exists || session == nil {
		session = newQuizSession()
		rs.sessions[quizEventID] = session
	}
	rs.mu.Unlock()
	return session
}

func (s *SessionStore) getSession(quizEventID uint) (*QuizSession, bool) {
	rs := &s.shards[quizEventID&(numSessionRoomShards-1)]
	rs.mu.RLock()
	session, exists := rs.sessions[quizEventID]
	rs.mu.RUnlock()
	return session, exists && session != nil
}

func (s *SessionStore) RecordAnswer(quizEventID uint, userID uint, ans QuizAnswer) int {
	session := s.getOrCreateSession(quizEventID)
	sh := &session.shards[userID&(numSessionShards-1)]

	sh.mu.Lock()
	userMap, ok := sh.answers[userID]
	if !ok {
		userMap = make(map[int]QuizAnswer)
		sh.answers[userID] = userMap
	}
	userMap[ans.QuestionID] = ans
	count := len(userMap)
	sh.mu.Unlock()
	return count
}

func (s *SessionStore) RecordAnswerAndList(quizEventID uint, userID uint, ans QuizAnswer) (int, []int) {
	session := s.getOrCreateSession(quizEventID)
	sh := &session.shards[userID&(numSessionShards-1)]

	sh.mu.Lock()
	userMap, ok := sh.answers[userID]
	if !ok {
		userMap = make(map[int]QuizAnswer)
		sh.answers[userID] = userMap
	}
	userMap[ans.QuestionID] = ans
	count := len(userMap)
	qids := make([]int, 0, count)
	for qid, a := range userMap {
		if !isEmptyQuizAnswerValue(a.Answer) {
			qids = append(qids, qid)
		}
	}
	sh.mu.Unlock()
	sort.Ints(qids)
	return count, qids
}

func (s *SessionStore) PopSession(quizEventID uint) map[uint]map[int]QuizAnswer {
	rs := &s.shards[quizEventID&(numSessionRoomShards-1)]
	rs.mu.Lock()
	session, exists := rs.sessions[quizEventID]
	if exists {
		delete(rs.sessions, quizEventID)
	}
	rs.mu.Unlock()

	if !exists || session == nil {
		return map[uint]map[int]QuizAnswer{}
	}

	copied := make(map[uint]map[int]QuizAnswer)
	for i := 0; i < numSessionShards; i++ {
		sh := &session.shards[i]
		sh.mu.Lock()
		for uid, ansMap := range sh.answers {
			inner := make(map[int]QuizAnswer, len(ansMap))
			for qid, a := range ansMap {
				inner[qid] = a
			}
			copied[uid] = inner
		}
		sh.mu.Unlock()
	}
	return copied
}

func (s *SessionStore) GetUserAnswers(quizEventID uint, userID uint) map[int]QuizAnswer {
	session, exists := s.getSession(quizEventID)
	if !exists {
		return map[int]QuizAnswer{}
	}
	sh := &session.shards[userID&(numSessionShards-1)]
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	ansMap, ok := sh.answers[userID]
	if !ok {
		return map[int]QuizAnswer{}
	}
	copied := make(map[int]QuizAnswer, len(ansMap))
	for qid, a := range ansMap {
		copied[qid] = a
	}
	return copied
}

func (s *SessionStore) SnapshotSession(quizEventID uint) map[uint]map[int]QuizAnswer {
	session, exists := s.getSession(quizEventID)
	if !exists {
		return map[uint]map[int]QuizAnswer{}
	}
	copied := make(map[uint]map[int]QuizAnswer)
	for i := 0; i < numSessionShards; i++ {
		sh := &session.shards[i]
		sh.mu.RLock()
		for uid, ansMap := range sh.answers {
			inner := make(map[int]QuizAnswer, len(ansMap))
			for qid, a := range ansMap {
				inner[qid] = a
			}
			copied[uid] = inner
		}
		sh.mu.RUnlock()
	}
	return copied
}

func (s *SessionStore) RestoreSession(quizEventID uint, answersByUser map[uint]map[int]QuizAnswer) {
	if len(answersByUser) == 0 {
		return
	}
	session := newQuizSession()
	for uid, ansMap := range answersByUser {
		sh := &session.shards[uid&(numSessionShards-1)]
		inner := make(map[int]QuizAnswer, len(ansMap))
		for qid, a := range ansMap {
			inner[qid] = a
		}
		sh.answers[uid] = inner
	}
	rs := &s.shards[quizEventID&(numSessionRoomShards-1)]
	rs.mu.Lock()
	rs.sessions[quizEventID] = session
	rs.mu.Unlock()
}

func isEmptyQuizAnswerValue(val any) bool {
	if val == nil {
		return true
	}
	if sArr, ok := val.([]any); ok {
		return len(sArr) == 0
	}
	if sStr, ok := val.([]string); ok {
		return len(sStr) == 0
	}
	if str, ok := val.(string); ok {
		return strings.TrimSpace(str) == ""
	}
	return false
}

func (s *SessionStore) GetAnsweredQuestionIDs(quizEventID uint) map[uint][]int {
	return s.GetAnsweredQuestionIDsLimited(quizEventID, 0)
}

func (s *SessionStore) GetAnsweredQuestionIDsLimited(quizEventID uint, maxUsers int) map[uint][]int {
	session, exists := s.getSession(quizEventID)
	out := make(map[uint][]int)
	if !exists {
		return out
	}
	for i := 0; i < numSessionShards; i++ {
		if maxUsers > 0 && len(out) >= maxUsers {
			break
		}
		sh := &session.shards[i]
		sh.mu.RLock()
		for uid, ansMap := range sh.answers {
			qids := make([]int, 0, len(ansMap))
			for qid, ans := range ansMap {
				if !isEmptyQuizAnswerValue(ans.Answer) {
					qids = append(qids, qid)
				}
			}
			sort.Ints(qids)
			out[uid] = qids
			if maxUsers > 0 && len(out) >= maxUsers {
				break
			}
		}
		sh.mu.RUnlock()
	}
	return out
}

func (s *SessionStore) ClearAll() {
	for i := 0; i < numSessionRoomShards; i++ {
		rs := &s.shards[i]
		rs.mu.Lock()
		rs.sessions = make(map[uint]*QuizSession)
		rs.mu.Unlock()
	}
}

type LeaderboardEntry struct {
	Rank          int            `json:"rank"`
	UserID        uint           `json:"user_id"`
	Email         string         `json:"email"`
	FullName      string         `json:"full_name"`
	ExpScore      int            `json:"exp_score"`
	ExtraInfoJson map[string]any `json:"extra_json_info,omitempty"`
}

func PrepareEndQuiz(quizEvent models.QuizEvent, store *SessionStore) ([]LeaderboardEntry, error) {
	channelCode := ""
	if quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}

	leaderboard, err := FinalizeQuiz(quizEvent.ID, channelCode, store)
	if err != nil {
		return nil, err
	}

	var refreshed models.QuizEvent
	if err := db.DB.First(&refreshed, quizEvent.ID).Error; err == nil {
		quizEvent = refreshed
	}

	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		return leaderboard, err
	}

	quizJson["status"] = "completed"
	quizEvent.Status = "completed"
	quizEvent.RoomStateJSON = nil
	if _, err := quizEvent.SetQuizJsonFileMap(quizJson); err != nil {
		return leaderboard, err
	}
	if err := db.DB.Model(&quizEvent).Updates(map[string]any{
		"status":          "completed",
		"quiz_json_file":  quizEvent.QuizJsonFile,
		"room_state_json": nil,
	}).Error; err != nil {
		InvalidateQuizCache(quizEvent.ID, channelCode)
		InvalidateResultsCache(quizEvent.ID)
		return leaderboard, err
	}

	InvalidateQuizCache(quizEvent.ID, channelCode)
	InvalidateResultsCache(quizEvent.ID)
	return leaderboard, nil
}

func FinalizeQuiz(quizEventID uint, channelCode string, store *SessionStore) ([]LeaderboardEntry, error) {
	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, quizEventID).Error; err != nil {
		return nil, fmt.Errorf("error loading quiz event: %w", err)
	}

	if channelCode == "" && quizEvent.ChannelCode != nil {
		channelCode = *quizEvent.ChannelCode
	}

	quizData, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		return nil, fmt.Errorf("error loading quiz json: %w", err)
	}

	var participantIDs []uint
	violationsMap := make(map[uint]int)
	if channelCode != "" {
		if room, exists := socManager.GetManager().GetRoom(channelCode); exists && room != nil {
			startMs, endMs := room.GetTimeBounds()
			if startMs > 0 {
				quizData["event_start_time"] = startMs
			}
			if endMs > 0 {
				quizData["event_end_time"] = endMs
			}
			_, _, totalPausedMs, _ := room.GetPauseState()
			if totalPausedMs > 0 {
				quizData["total_paused_ms"] = totalPausedMs
			}
			participantIDs = room.GetParticipantIDs()
			violationsMap = room.GetViolations()
		}
	}

	if _, err := quizEvent.SetQuizJsonFileMap(quizData); err != nil {
		log.Printf("Warning: failed updating quiz time bounds in json: %v", err)
	}
	_ = db.DB.Save(&quizEvent).Error

	answersByUser := map[uint]map[int]QuizAnswer{}
	if store != nil {
		answersByUser = store.PopSession(quizEventID)
	}

	allStudentIDs := make(map[uint]bool, len(answersByUser)+len(participantIDs))
	for uid := range answersByUser {
		if uid != quizEvent.UserID {
			allStudentIDs[uid] = true
		}
	}
	for _, uid := range participantIDs {
		if uid != quizEvent.UserID {
			allStudentIDs[uid] = true
		}
	}

	if len(allStudentIDs) > 0 {
		uids := make([]uint, 0, len(allStudentIDs))
		for uid := range allStudentIDs {
			uids = append(uids, uid)
		}

		resultsBatch := make([]models.EventResult, len(uids))
		workers := runtime.GOMAXPROCS(0)
		if workers < 1 {
			workers = 1
		}
		if len(uids) < 64 {
			workers = 1
		} else if workers > len(uids) {
			workers = len(uids)
		}

		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					i := int(nextIdx.Add(1) - 1)
					if i >= len(uids) {
						return
					}
					uid := uids[i]
					ansMap := answersByUser[uid]
					if ansMap == nil {
						ansMap = map[int]QuizAnswer{}
					}
					score, analytics := CalculateResults(ansMap, quizData)
					analytics["integrity_violations"] = violationsMap[uid]
					analyticsBytes, _ := json.Marshal(analytics)
					analyticsJson := datatypes.JSON(analyticsBytes)
					resultsBatch[i] = models.EventResult{
						UserID:        uid,
						QuizEventID:   quizEventID,
						ExpScore:      score,
						ExtraInfoJson: &analyticsJson,
					}
				}
			}()
		}
		wg.Wait()

		if txErr := db.DB.Transaction(func(tx *gorm.DB) error {
			return tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "user_id"}, {Name: "quiz_event_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"exp_score", "extra_info_json", "deleted_at", "updated_at"}),
			}).CreateInBatches(resultsBatch, 500).Error
		}); txErr != nil {
			log.Printf("Error batch saving EventResults for quiz %d: %v", quizEventID, txErr)
		}
	}

	InvalidateResultsCache(quizEventID)
	return BuildCompactLeaderboard(quizEventID, 200)
}

func BuildCompactLeaderboard(quizEventID uint, limit int) ([]LeaderboardEntry, error) {
	query := db.DB.Preload("User").Preload("User.UserDetails").
		Where("quiz_event_id = ?", quizEventID).
		Order("exp_score DESC, updated_at ASC")
	if limit > 0 {
		query = query.Limit(limit)
	}

	var results []models.EventResult
	if err := query.Find(&results).Error; err != nil {
		return nil, err
	}

	leaderboard := make([]LeaderboardEntry, 0, len(results))
	for idx, res := range results {
		email := ""
		fullName := ""
		if res.User != nil {
			email = res.User.Email
			if res.User.UserDetails.FullName != "" {
				fullName = res.User.UserDetails.FullName
			} else {
				fullName = res.User.Email
			}
		}

		var summaryExtra map[string]any
		if res.ExtraInfoJson != nil && len(*res.ExtraInfoJson) > 0 {
			var counts struct {
				CorrectCount        int `json:"correct_count"`
				WrongCount          int `json:"wrong_count"`
				TotalQuestions      int `json:"total_questions"`
				IntegrityViolations int `json:"integrity_violations"`
			}
			if json.Unmarshal(*res.ExtraInfoJson, &counts) == nil {
				summaryExtra = map[string]any{
					"correct_count":        counts.CorrectCount,
					"wrong_count":          counts.WrongCount,
					"total_questions":      counts.TotalQuestions,
					"integrity_violations": counts.IntegrityViolations,
				}
			}
		}

		leaderboard = append(leaderboard, LeaderboardEntry{
			Rank:          idx + 1,
			UserID:        res.UserID,
			Email:         email,
			FullName:      fullName,
			ExpScore:      res.ExpScore,
			ExtraInfoJson: summaryExtra,
		})
	}
	return leaderboard, nil
}

func BuildLeaderboard(quizEventID uint) ([]LeaderboardEntry, error) {
	var results []models.EventResult
	if err := db.DB.Preload("User").Preload("User.UserDetails").
		Where("quiz_event_id = ?", quizEventID).
		Order("exp_score DESC, updated_at ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	leaderboard := make([]LeaderboardEntry, 0, len(results))
	for idx, res := range results {
		email := ""
		fullName := ""
		if res.User != nil {
			email = res.User.Email
			if res.User.UserDetails.FullName != "" {
				fullName = res.User.UserDetails.FullName
			} else {
				fullName = res.User.Email
			}
		}

		var extraMap map[string]any
		if res.ExtraInfoJson != nil && len(*res.ExtraInfoJson) > 0 {
			_ = json.Unmarshal(*res.ExtraInfoJson, &extraMap)
		}

		leaderboard = append(leaderboard, LeaderboardEntry{
			Rank:          idx + 1,
			UserID:        res.UserID,
			Email:         email,
			FullName:      fullName,
			ExpScore:      res.ExpScore,
			ExtraInfoJson: extraMap,
		})
	}
	return leaderboard, nil
}

type QuestionBreakdownItem struct {
	QuestionID     int     `json:"question_id"`
	Text           string  `json:"text"`
	Type           string  `json:"type"`
	Correct        bool    `json:"correct"`
	Unanswered     bool    `json:"unanswered"`
	PointsEarned   int     `json:"points_earned"`
	PointsPossible int     `json:"points_possible"`
	StudentAnswer  any     `json:"student_answer,omitempty"`
	CorrectAnswer  any     `json:"correct_answer,omitempty"`
	TimeTakenSec   float64 `json:"time_taken_sec,omitempty"`
}

func CalculateResults(answers map[int]QuizAnswer, quizData map[string]any) (int, map[string]any) {
	type AnswerAnalytics struct {
		Answers           map[int]QuizAnswer      `json:"answers"`
		CorrectCount      int                     `json:"correct_count"`
		WrongCount        int                     `json:"wrong_count"`
		TotalQuestions    int                     `json:"total_questions"`
		TimeStats         map[int]float64         `json:"time_stats"`
		QuestionBreakdown []QuestionBreakdownItem `json:"question_breakdown"`
	}

	if answers == nil {
		answers = map[int]QuizAnswer{}
	}

	analytics := &AnswerAnalytics{
		Answers:           answers,
		TimeStats:         make(map[int]float64),
		QuestionBreakdown: make([]QuestionBreakdownItem, 0),
	}

	score := 0
	startMs, _ := toInt64(quizData["event_start_time"])
	totalPausedMs, _ := toInt64(quizData["total_paused_ms"])
	questions, _ := quizData["questions"].([]any)
	analytics.TotalQuestions = len(questions)

	for idx, q := range questions {
		qMap, ok := q.(map[string]any)
		if !ok {
			continue
		}

		qID, ok := toInt(qMap["id"])
		if !ok {
			qID = idx + 1
		}
		qText, _ := qMap["text"].(string)
		qType := strings.TrimSpace(strings.ToLower(fmt.Sprint(qMap["type"])))
		points, ok := toInt(qMap["points"])
		if !ok || points < 0 {
			points = 0
		}

		ans, exists := answers[qID]
		isCorrect := false
		unanswered := !exists || isEmptyQuizAnswerValue(ans.Answer)
		partialEarned := 0

		var correctAnswerVal any
		var timeTakenSec float64

		switch qType {
		case "mcq", "msq", "true_false":
			correctAnswerVal = extractCorrectOptionOriginals(qMap)
		case "numeric":
			correctAnswerVal = qMap["correct_answer"]
		case "short_answer":
			correctAnswerVal = extractAcceptedStrings(qMap)
		}

		if !unanswered {
			switch qType {
			case "mcq", "true_false":
				correctOpts := extractCorrectOptionSet(qMap)
				selected := extractStringChoices(ans.Answer)
				if len(selected) > 0 && correctOpts[selected[0]] {
					isCorrect = true
				}
			case "msq":
				correctOpts := extractCorrectOptionSet(qMap)
				selected := extractStringChoices(ans.Answer)
				selectedSet := make(map[string]bool, len(selected))
				for _, s := range selected {
					selectedSet[s] = true
				}
				if len(correctOpts) > 0 && len(selectedSet) > 0 {
					matched := 0
					wrongPicked := 0
					for s := range selectedSet {
						if correctOpts[s] {
							matched++
						} else {
							wrongPicked++
						}
					}
					if wrongPicked == 0 && matched == len(correctOpts) {
						isCorrect = true
					} else if toBool(qMap["partial_credit"]) && wrongPicked == 0 && matched > 0 {
						partialEarned = int(math.Round(float64(points) * float64(matched) / float64(len(correctOpts))))
					}
				}
			case "numeric":
				correctVal, cOK := toFloat64(qMap["correct_answer"])
				studentVal, sOK := toFloat64(ans.Answer)
				tol := 1e-6
				if customTol, hasTol := toFloat64(qMap["tolerance"]); hasTol && customTol >= 0 {
					tol = customTol
				}
				if cOK && sOK && math.Abs(studentVal-correctVal) <= tol {
					isCorrect = true
				}
			case "short_answer":
				accepted := extractAcceptedStrings(qMap)
				studentStr := strings.TrimSpace(extractRawAnswerString(ans.Answer))
				caseSensitive := toBool(qMap["case_sensitive"])
				useRegex := toBool(qMap["use_regex"])
				for _, pattern := range accepted {
					p := strings.TrimSpace(pattern)
					if p == "" {
						continue
					}
					if useRegex {
						regexPattern := p
						if !caseSensitive && !strings.HasPrefix(regexPattern, "(?i)") {
							regexPattern = "(?i)" + regexPattern
						}
						if re, err := regexp.Compile(regexPattern); err == nil && re.MatchString(studentStr) {
							isCorrect = true
							break
						}
					} else if caseSensitive {
						if studentStr == p {
							isCorrect = true
							break
						}
					} else if strings.EqualFold(studentStr, p) {
						isCorrect = true
						break
					}
				}
			}

			if startMs > 0 && ans.Timestamp >= startMs {
				elapsed := float64(ans.Timestamp-startMs-totalPausedMs) / 1000.0
				if elapsed < 0 {
					elapsed = 0
				}
				timeTakenSec = math.Round(elapsed*100) / 100
				analytics.TimeStats[qID] = timeTakenSec
			}
		}

		earned := 0
		if isCorrect {
			score += points
			earned = points
			analytics.CorrectCount++
		} else if partialEarned > 0 {
			score += partialEarned
			earned = partialEarned
			analytics.WrongCount++
		} else {
			analytics.WrongCount++
			if !unanswered {
				if neg, ok := toInt(qMap["negative_points"]); ok && neg > 0 {
					earned = -neg
					score += earned
				}
			}
		}

		var studentAnsVal any
		if !unanswered {
			studentAnsVal = ans.Answer
		}

		analytics.QuestionBreakdown = append(analytics.QuestionBreakdown, QuestionBreakdownItem{
			QuestionID:     qID,
			Text:           qText,
			Type:           qType,
			Correct:        isCorrect,
			Unanswered:     unanswered,
			PointsEarned:   earned,
			PointsPossible: points,
			StudentAnswer:  studentAnsVal,
			CorrectAnswer:  correctAnswerVal,
			TimeTakenSec:   timeTakenSec,
		})
	}

	mapified, err := StructToMap(analytics)
	if err != nil {
		return score, map[string]any{}
	}
	return score, mapified
}

func extractAcceptedStrings(qMap map[string]any) []string {
	out := make([]string, 0)
	if rawList, ok := qMap["accepted_answers"].([]any); ok {
		for _, item := range rawList {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	} else if strList, ok := qMap["accepted_answers"].([]string); ok {
		for _, s := range strList {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	if len(out) == 0 {
		if single, ok := qMap["correct_answer"].(string); ok && strings.TrimSpace(single) != "" {
			out = append(out, strings.TrimSpace(single))
		}
	}
	return out
}

func extractRawAnswerString(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case []string:
		if len(v) > 0 {
			return v[0]
		}
	case []any:
		if len(v) > 0 {
			return fmt.Sprint(v[0])
		}
	case float64, int, int64:
		return fmt.Sprint(v)
	}
	return ""
}

func extractCorrectOptionOriginals(qMap map[string]any) []string {
	out := make([]string, 0)
	opts, ok := qMap["options"].([]any)
	if !ok {
		return out
	}
	for _, opt := range opts {
		optMap, ok := opt.(map[string]any)
		if !ok {
			continue
		}
		if toBool(optMap["correct"]) {
			if txt, ok := optMap["option"].(string); ok && strings.TrimSpace(txt) != "" {
				out = append(out, txt)
			}
		}
	}
	return out
}

func extractCorrectOptionSet(qMap map[string]any) map[string]bool {
	set := make(map[string]bool)
	opts, ok := qMap["options"].([]any)
	if !ok {
		return set
	}
	for _, opt := range opts {
		optMap, ok := opt.(map[string]any)
		if !ok {
			continue
		}
		if toBool(optMap["correct"]) {
			if txt, ok := optMap["option"].(string); ok {
				norm := strings.TrimSpace(strings.ToLower(txt))
				if norm != "" {
					set[norm] = true
				}
			}
		}
	}
	return set
}

func extractStringChoices(val any) []string {
	out := make([]string, 0)
	switch v := val.(type) {
	case string:
		norm := strings.TrimSpace(strings.ToLower(v))
		if norm != "" {
			out = append(out, norm)
		}
	case []string:
		for _, item := range v {
			norm := strings.TrimSpace(strings.ToLower(item))
			if norm != "" {
				out = append(out, norm)
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				norm := strings.TrimSpace(strings.ToLower(s))
				if norm != "" {
					out = append(out, norm)
				}
			}
		}
	}
	return out
}

func toBool(val any) bool {
	b, ok := val.(bool)
	return ok && b
}

func toInt(val any) (int, bool) {
	switch v := val.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		n, err := v.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	default:
		return 0, false
	}
}

func toInt64(val any) (int64, bool) {
	switch v := val.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func toFloat64(val any) (float64, bool) {
	switch v := val.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func StructToMap(data any) (map[string]any, error) {
	jsonData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	var result map[string]any
	if err := json.Unmarshal(jsonData, &result); err != nil {
		return nil, err
	}
	return result, nil
}
