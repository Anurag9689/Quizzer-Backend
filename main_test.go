package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/websocket"
	"gorm.io/datatypes"
)

func setupTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	tmpDir := t.TempDir()
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("SQLITE_PATH", filepath.Join(tmpDir, "quizzer_test.db"))
	t.Setenv("QUIZ_JSONS_DIR", filepath.Join(tmpDir, "quiz_jsons"))
	t.Setenv("MEDIA_UPLOAD_DIR", filepath.Join(tmpDir, "uploads"))
	t.Setenv("SECRET_KEY", "test-secret-key-for-quizzer-suite")
	t.Setenv("ADMIN_KEY", "test-admin-key")
	t.Setenv("SEND_OTP_FLAG", "no")
	t.Setenv("CORS_ALLOWED_ORIGINS", "*")

	socManager.GetManager().Reset()
	sockets.GetSessionStore().ClearAll()

	database := db.Init()
	t.Cleanup(func() {
		socManager.GetManager().Reset()
		sockets.GetSessionStore().ClearAll()
		if sqlDB, err := database.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	srv := httptest.NewServer(NewRouter())
	t.Cleanup(srv.Close)
	return srv
}

func doJSON(t *testing.T, client *http.Client, method, url string, token string, body any) (int, map[string]any, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode json: %v", err)
		}
	}
	req, err := http.NewRequest(method, url, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	defer resp.Body.Close()

	var rawBuf bytes.Buffer
	_, _ = rawBuf.ReadFrom(resp.Body)
	raw := rawBuf.Bytes()

	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	return resp.StatusCode, decoded, raw
}

func registerAndLogin(t *testing.T, client *http.Client, baseURL, email, password, role, fullName, adminKey string) (string, uint) {
	t.Helper()
	status, regRes, raw := doJSON(t, client, http.MethodPost, baseURL+"/register", "", map[string]any{
		"email":     email,
		"password":  password,
		"role":      role,
		"full_name": fullName,
		"admin_key": adminKey,
	})
	if status != http.StatusOK {
		t.Fatalf("register %s failed (%d): %s", email, status, string(raw))
	}
	otp, _ := regRes["otp"].(string)
	if otp == "" {
		t.Fatalf("expected dev otp in response for %s", email)
	}

	status, verRes, raw := doJSON(t, client, http.MethodPost, baseURL+"/verify-email", "", map[string]any{
		"email": email,
		"otp":   otp,
	})
	if status != http.StatusCreated {
		t.Fatalf("verify-email %s failed (%d): %s", email, status, string(raw))
	}
	token, _ := verRes["token"].(string)
	userMap, _ := verRes["user"].(map[string]any)
	uidFloat, _ := userMap["ID"].(float64)
	if token == "" || uidFloat == 0 {
		t.Fatalf("expected token and user.ID in verify response, got: %s", string(raw))
	}
	return token, uint(uidFloat)
}

func TestAuthAndOTPLifecycle(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()

	// Wrong admin key rejected
	st, _, _ := doJSON(t, client, http.MethodPost, srv.URL+"/register", "", map[string]any{
		"email":     "badadmin@example.com",
		"password":  "secret123",
		"role":      "admin",
		"admin_key": "wrong",
	})
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for bad admin_key, got %d", st)
	}

	// Register student and test wrong OTP before correct OTP
	st, regBody, _ := doJSON(t, client, http.MethodPost, srv.URL+"/register", "", map[string]any{
		"email":     "Alice@Example.com",
		"password":  "pass1234",
		"role":      "student",
		"full_name": "Alice Tester",
	})
	if st != http.StatusOK {
		t.Fatalf("register failed: %d", st)
	}
	otp := regBody["otp"].(string)

	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/verify-email", "", map[string]any{
		"email": "alice@example.com",
		"otp":   "000000",
	})
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong OTP, got %d", st)
	}

	st, verBody, _ := doJSON(t, client, http.MethodPost, srv.URL+"/verify-email", "", map[string]any{
		"email": "alice@example.com",
		"otp":   otp,
	})
	if st != http.StatusCreated {
		t.Fatalf("expected 201 on valid OTP, got %d", st)
	}
	token := verBody["token"].(string)

	// Duplicate registration rejected
	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/register", "", map[string]any{
		"email":    "alice@example.com",
		"password": "pass1234",
		"role":     "student",
	})
	if st != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate registration, got %d", st)
	}

	// Empty OTP password reset must fail
	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/change-password", "", map[string]any{
		"email":    "alice@example.com",
		"password": "hackedpassword",
		"otp":      "",
	})
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 on empty reset OTP bypass attempt, got %d", st)
	}

	// Valid forgot-password & change-password flow
	st, fpBody, _ := doJSON(t, client, http.MethodPost, srv.URL+"/forgot-password", "", map[string]any{
		"email": "alice@example.com",
	})
	if st != http.StatusOK {
		t.Fatalf("forgot-password failed: %d", st)
	}
	resetOTP := fpBody["otp"].(string)

	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/change-password", "", map[string]any{
		"email":    "alice@example.com",
		"password": "newpassword123",
		"otp":      resetOTP,
	})
	if st != http.StatusOK {
		t.Fatalf("change-password failed: %d", st)
	}

	// Reusing reset OTP must fail
	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/change-password", "", map[string]any{
		"email":    "alice@example.com",
		"password": "anotherpassword",
		"otp":      resetOTP,
	})
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 on reused reset OTP, got %d", st)
	}

	// Login with new password succeeds
	st, loginBody, _ := doJSON(t, client, http.MethodPost, srv.URL+"/login", "", map[string]any{
		"email":    "alice@example.com",
		"password": "newpassword123",
	})
	if st != http.StatusOK || loginBody["token"] == "" {
		t.Fatalf("login with updated password failed: %d", st)
	}

	// Profile update
	st, profBody, _ := doJSON(t, client, http.MethodPatch, srv.URL+"/user/profile", token, map[string]any{
		"full_name":  "Alice Updated",
		"department": "CSE",
	})
	if st != http.StatusOK {
		t.Fatalf("profile update failed: %d", st)
	}
	details := profBody["user_details"].(map[string]any)
	if details["full_name"] != "Alice Updated" || details["department"] != "CSE" {
		t.Fatalf("unexpected updated profile: %+v", details)
	}
}

func TestRBACEnforcement(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()

	studentToken, _ := registerAndLogin(t, client, srv.URL, "stud@example.com", "pass1234", "student", "Student One", "")
	teacherAToken, _ := registerAndLogin(t, client, srv.URL, "teachA@example.com", "pass1234", "teacher", "Teacher A", "")
	teacherBToken, _ := registerAndLogin(t, client, srv.URL, "teachB@example.com", "pass1234", "teacher", "Teacher B", "")

	// Student blocked from admin and teacher routes
	st, _, _ := doJSON(t, client, http.MethodGet, srv.URL+"/user/list", studentToken, nil)
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for student on /user/list, got %d", st)
	}
	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/quiz", studentToken, map[string]any{
		"quiz_event_name": "Illegal Quiz",
		"quiz_json": map[string]any{
			"duration":  60,
			"questions": []any{map[string]any{"id": 1, "type": "numeric", "correct_answer": 4, "points": 5}},
		},
	})
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for student on POST /quiz, got %d", st)
	}

	// Teacher A creates quiz
	st, createBody, _ := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherAToken, map[string]any{
		"quiz_event_name": "Math Quiz",
		"quiz_json": map[string]any{
			"duration":  60,
			"questions": []any{map[string]any{"id": 1, "text": "2+2?", "type": "numeric", "correct_answer": 4, "points": 5}},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("teacher A create quiz failed: %d", st)
	}
	quizEvent := createBody["quiz_event"].(map[string]any)
	quizID := int(quizEvent["ID"].(float64))
	channelCode := quizEvent["channel_code"].(string)

	// Host cannot join own quiz as a student
	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", teacherAToken, map[string]any{
		"channel_code": channelCode,
	})
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 when host tries to join own quiz via /quiz/join, got %d", st)
	}

	// Teacher B cannot start or end Teacher A's quiz
	st, _, _ = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherBToken, nil)
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for teacher B starting teacher A quiz, got %d", st)
	}
	st, _, _ = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherBToken, nil)
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for teacher B ending teacher A quiz, got %d", st)
	}

	// Non-existent quiz end returns 404 without panicking
	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/99999/end", teacherAToken, nil)
	if st != http.StatusNotFound {
		t.Fatalf("expected 404 for missing quiz on /end, got %d", st)
	}
}

func TestCalculateResultsUnit(t *testing.T) {
	quizData := map[string]any{
		"event_start_time": int64(10000),
		"questions": []any{
			map[string]any{
				"id":     float64(1),
				"text":   "Capital of France?",
				"type":   "mcq",
				"points": float64(5),
				"options": []any{
					map[string]any{"option": "London", "correct": false},
					map[string]any{"option": "Paris", "correct": true},
					map[string]any{"option": "Berlin", "correct": false},
				},
			},
			map[string]any{
				"id":     float64(2),
				"text":   "Select mammals",
				"type":   "msq",
				"points": float64(4),
				"options": []any{
					map[string]any{"option": "Humans", "correct": true},
					map[string]any{"option": "Elephants", "correct": true},
					map[string]any{"option": "Birds", "correct": false},
				},
			},
			map[string]any{
				"id":             float64(3),
				"text":           "7 * 3",
				"type":           "numeric",
				"points":         float64(3),
				"correct_answer": float64(21),
			},
		},
	}

	// All correct: case/whitespace difference on MCQ, reversed MSQ order, string numeric
	answers := map[int]utils.QuizAnswer{
		1: {QuestionID: 1, Answer: []any{"  paris "}, Timestamp: 12500},
		2: {QuestionID: 2, Answer: []any{"Elephants", "Humans"}, Timestamp: 15000},
		3: {QuestionID: 3, Answer: "21", Timestamp: 18500},
	}
	score, analytics := utils.CalculateResults(answers, quizData)
	if score != 12 {
		t.Fatalf("expected score 12, got %d", score)
	}
	if int(analytics["correct_count"].(float64)) != 3 || int(analytics["wrong_count"].(float64)) != 0 {
		t.Fatalf("unexpected counts: %+v", analytics)
	}
	timeStats := analytics["time_stats"].(map[string]any)
	if timeStats["1"].(float64) != 2.5 {
		t.Fatalf("expected time_stats[1]=2.5, got %v", timeStats["1"])
	}

	// Wrong MCQ should count WrongCount once per question, not once per option
	wrongAnswers := map[int]utils.QuizAnswer{
		1: {QuestionID: 1, Answer: []any{"London"}, Timestamp: 11000},
		2: {QuestionID: 2, Answer: []any{"Humans"}, Timestamp: 12000}, // missing Elephants
	}
	score2, analytics2 := utils.CalculateResults(wrongAnswers, quizData)
	if score2 != 0 {
		t.Fatalf("expected score 0, got %d", score2)
	}
	if int(analytics2["correct_count"].(float64)) != 0 || int(analytics2["wrong_count"].(float64)) != 3 {
		t.Fatalf("expected 0 correct / 3 wrong, got %+v", analytics2)
	}
}

func dialTestWS(t *testing.T, wsBase, channelCode, token string) *websocket.Conn {
	t.Helper()
	u := fmt.Sprintf("%s/ws?channel_code=%s&token=%s", wsBase, channelCode, token)
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	return conn
}

func readMsgOfType(t *testing.T, conn *websocket.Conn, wantType string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		var msg map[string]any
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("ws read waiting for %q failed: %v", wantType, err)
		}
		if typ, _ := msg["type"].(string); typ == wantType {
			return msg
		}
	}
	t.Fatalf("timed out waiting for ws message %q", wantType)
	return nil
}

func TestFullQuizWebSocketE2E(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "host@example.com", "pass1234", "teacher", "Prof Host", "")
	s1Tok, _ := registerAndLogin(t, client, srv.URL, "s1@example.com", "pass1234", "student", "Student One", "")
	s2Tok, _ := registerAndLogin(t, client, srv.URL, "s2@example.com", "pass1234", "student", "Student Two", "")
	s3Tok, s3ID := registerAndLogin(t, client, srv.URL, "s3@example.com", "pass1234", "student", "Student Three", "")

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "E2E Live Quiz",
		"quiz_json": map[string]any{
			"duration": 60,
			"questions": []any{
				map[string]any{
					"id": 1, "text": "Capital of France?", "type": "mcq", "points": 5,
					"options": []any{
						map[string]any{"option": "London", "correct": false},
						map[string]any{"option": "Paris", "correct": true},
					},
				},
				map[string]any{
					"id": 2, "text": "Mammals?", "type": "msq", "points": 4,
					"options": []any{
						map[string]any{"option": "Humans", "correct": true},
						map[string]any{"option": "Elephants", "correct": true},
						map[string]any{"option": "Birds", "correct": false},
					},
				},
				map[string]any{
					"id": 3, "text": "7 * 3?", "type": "numeric", "points": 3, "correct_answer": 21,
				},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create quiz failed (%d): %s", st, string(raw))
	}
	channelCode := createBody["channel_code"].(string)
	quizID := int(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	// Join all 3 students
	for _, tok := range []string{s1Tok, s2Tok, s3Tok} {
		st, _, raw = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", tok, map[string]any{"channel_code": channelCode})
		if st != http.StatusOK {
			t.Fatalf("join failed (%d): %s", st, string(raw))
		}
	}

	teacherWS := dialTestWS(t, wsBase, channelCode, teacherTok)
	defer teacherWS.Close()
	readMsgOfType(t, teacherWS, sockets.MsgTypeRoomJoined)

	s1WS := dialTestWS(t, wsBase, channelCode, s1Tok)
	defer s1WS.Close()
	readMsgOfType(t, s1WS, sockets.MsgTypeRoomJoined)

	s2WS := dialTestWS(t, wsBase, channelCode, s2Tok)
	defer s2WS.Close()
	readMsgOfType(t, s2WS, sockets.MsgTypeRoomJoined)

	s3WS := dialTestWS(t, wsBase, channelCode, s3Tok)
	defer s3WS.Close()
	readMsgOfType(t, s3WS, sockets.MsgTypeRoomJoined)

	// Teacher kicks s3 and stays connected
	if err := teacherWS.WriteJSON(map[string]any{
		"type":    sockets.MsgTypeRemoveClients,
		"payload": map[string]any{"client_list": []uint{s3ID}},
	}); err != nil {
		t.Fatalf("teacher kick failed: %v", err)
	}
	readMsgOfType(t, s3WS, sockets.MsgTypeRemoveClient)
	readMsgOfType(t, teacherWS, "clients_removed")

	// Start quiz
	st, _, raw = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("start quiz failed (%d): %s", st, string(raw))
	}

	s1Start := readMsgOfType(t, s1WS, sockets.MsgTypeQuizStarted)
	readMsgOfType(t, s2WS, sockets.MsgTypeQuizStarted)
	readMsgOfType(t, teacherWS, sockets.MsgTypeQuizStarted)

	// Verify correct answers were stripped from student WS payload
	s1Bytes, _ := json.Marshal(s1Start["payload"])
	if strings.Contains(string(s1Bytes), `"correct"`) || strings.Contains(string(s1Bytes), `"correct_answer"`) {
		t.Fatalf("student start payload leaked answers: %s", string(s1Bytes))
	}

	// Students submit answers concurrently
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = s1WS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": []string{"Paris"}}})
		_ = s1WS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 2, "answer": []string{"Elephants", "Humans"}}})
		_ = s1WS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 3, "answer": 21}})
	}()
	go func() {
		defer wg.Done()
		_ = s2WS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": []string{"London"}}})
	}()
	wg.Wait()

	// Wait for acknowledgments so all answers are recorded before EndQuiz
	readMsgOfType(t, s1WS, sockets.MsgTypeAnswerAck)
	readMsgOfType(t, s1WS, sockets.MsgTypeAnswerAck)
	readMsgOfType(t, s1WS, sockets.MsgTypeAnswerAck)
	readMsgOfType(t, s2WS, sockets.MsgTypeAnswerAck)

	// End quiz
	st, endBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("end quiz failed (%d): %s", st, string(raw))
	}
	if endBody["status"] != "quiz finalized" {
		t.Fatalf("unexpected end response: %+v", endBody)
	}

	readMsgOfType(t, s1WS, sockets.MsgTypeEndQuiz)
	readMsgOfType(t, s2WS, sockets.MsgTypeEndQuiz)
	readMsgOfType(t, teacherWS, sockets.MsgTypeEndQuiz)

	// Verify leaderboard has 2 distinct rows (s1: 12, s2: 0)
	st, resultsBody, raw := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("get quiz results failed (%d): %s", st, string(raw))
	}
	lb, ok := resultsBody["leaderboard"].([]any)
	if !ok || len(lb) != 2 {
		t.Fatalf("expected 2 leaderboard rows, got %s", string(raw))
	}
	first := lb[0].(map[string]any)
	second := lb[1].(map[string]any)
	if first["email"] != "s1@example.com" || int(first["exp_score"].(float64)) != 12 {
		t.Fatalf("expected s1 first with 12 pts, got %+v", first)
	}
	if second["email"] != "s2@example.com" || int(second["exp_score"].(float64)) != 0 {
		t.Fatalf("expected s2 second with 0 pts, got %+v", second)
	}

	// Verify student results endpoint works
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/student/results", nil)
	req.Header.Set("Authorization", "Bearer "+s1Tok)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /student/results failed: %v", err)
	}
	defer resp.Body.Close()
	var s1Results []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&s1Results); err != nil || len(s1Results) != 1 {
		t.Fatalf("expected 1 student result for s1, got %v (err=%v)", s1Results, err)
	}
	if int(s1Results[0]["exp_score"].(float64)) != 12 {
		t.Fatalf("expected student result score 12, got %+v", s1Results[0])
	}
}

func TestPauseResumeAndLockoutE2E(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "pausehost@example.com", "pass1234", "teacher", "Host Pause", "")
	sTok, _ := registerAndLogin(t, client, srv.URL, "pausestudent@example.com", "pass1234", "student", "Student Pause", "")

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "Pause Test Quiz",
		"quiz_json": map[string]any{
			"duration": 60,
			"questions": []any{
				map[string]any{
					"id": 1, "text": "2+2?", "type": "numeric", "points": 5, "correct_answer": 4,
				},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create failed (%d): %s", st, string(raw))
	}
	channelCode := createBody["channel_code"].(string)
	quizID := int(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	st, _, raw = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", sTok, map[string]any{"channel_code": channelCode})
	if st != http.StatusOK {
		t.Fatalf("join failed (%d): %s", st, string(raw))
	}

	teacherWS := dialTestWS(t, wsBase, channelCode, teacherTok)
	defer teacherWS.Close()
	readMsgOfType(t, teacherWS, sockets.MsgTypeRoomJoined)

	sWS := dialTestWS(t, wsBase, channelCode, sTok)
	defer sWS.Close()
	readMsgOfType(t, sWS, sockets.MsgTypeRoomJoined)

	st, _, raw = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("start failed (%d): %s", st, string(raw))
	}
	readMsgOfType(t, sWS, sockets.MsgTypeQuizStarted)
	readMsgOfType(t, teacherWS, sockets.MsgTypeQuizStarted)

	// Pause quiz
	st, pauseBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/pause", srv.URL, quizID), teacherTok, map[string]any{
		"reason": "Clarifying question 1",
	})
	if st != http.StatusOK || pauseBody["status"] != "paused" {
		t.Fatalf("pause failed (%d): %s", st, string(raw))
	}
	pEvt := readMsgOfType(t, sWS, sockets.MsgTypePauseQuiz)
	if pEvt["payload"].(map[string]any)["reason"] != "Clarifying question 1" {
		t.Fatalf("unexpected pause payload: %+v", pEvt)
	}
	readMsgOfType(t, teacherWS, sockets.MsgTypePauseQuiz)

	// Student answer while paused must be rejected with QUIZ_PAUSED
	if err := sWS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": 99}}); err != nil {
		t.Fatalf("write answer failed: %v", err)
	}
	errMsg := readMsgOfType(t, sWS, "error")
	if errMsg["code"] != "QUIZ_PAUSED" {
		t.Fatalf("expected QUIZ_PAUSED error, got %+v", errMsg)
	}

	// Resume quiz
	st, resumeBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/resume", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK || resumeBody["status"] != "active" {
		t.Fatalf("resume failed (%d): %s", st, string(raw))
	}
	readMsgOfType(t, sWS, sockets.MsgTypeResumeQuiz)
	readMsgOfType(t, teacherWS, sockets.MsgTypeResumeQuiz)

	// Now valid answer succeeds
	if err := sWS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": 4}}); err != nil {
		t.Fatalf("write answer after resume failed: %v", err)
	}
	readMsgOfType(t, sWS, sockets.MsgTypeAnswerAck)

	st, endBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("end failed (%d): %s", st, string(raw))
	}
	lb := endBody["leaderboard"].([]any)
	if int(lb[0].(map[string]any)["exp_score"].(float64)) != 5 {
		t.Fatalf("expected score 5 from post-resume answer, got %+v", lb[0])
	}
}

func TestPostQuizReviewSettingsAndSanitization(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "revteach@example.com", "pass1234", "teacher", "Rev Teach", "")
	sTok, _ := registerAndLogin(t, client, srv.URL, "revstud@example.com", "pass1234", "student", "Rev Stud", "")

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "Review Gated Quiz",
		"quiz_json": map[string]any{
			"duration": 60,
			"settings": map[string]any{
				"allow_student_review": false,
				"show_correct_answers": true,
				"show_explanations":    true,
				"show_leaderboard":     true,
			},
			"questions": []any{
				map[string]any{
					"id":               1,
					"text":             "",
					"content_html":     `<p>Compute <strong>5 + 5</strong></p><script>alert(1)</script>`,
					"explanation_html": `<p>Sum is ten</p>`,
					"type":             "numeric",
					"points":           10,
					"correct_answer":   10,
				},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create failed (%d): %s", st, string(raw))
	}
	channelCode := createBody["channel_code"].(string)
	quizID := int(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", sTok, map[string]any{"channel_code": channelCode})
	if st != http.StatusOK {
		t.Fatalf("join failed: %d", st)
	}
	sWS := dialTestWS(t, wsBase, channelCode, sTok)
	defer sWS.Close()
	readMsgOfType(t, sWS, sockets.MsgTypeRoomJoined)

	st, _, _ = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("start failed: %d", st)
	}
	sStart := readMsgOfType(t, sWS, sockets.MsgTypeQuizStarted)
	sStartBytes, _ := json.Marshal(sStart)
	if strings.Contains(string(sStartBytes), "<script>") || strings.Contains(string(sStartBytes), `"explanation_html"`) || strings.Contains(string(sStartBytes), "Sum is ten") {
		t.Fatalf("xss script or explanation leaked in start payload: %s", string(sStartBytes))
	}

	_ = sWS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": 7}})
	readMsgOfType(t, sWS, sockets.MsgTypeAnswerAck)

	st, _, _ = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("end failed: %d", st)
	}

	// While allow_student_review=false, student GET /quiz/{id}/results hides my_review and detail hides correct_answer
	st, studRes, _ := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), sTok, nil)
	if st != http.StatusOK || studRes["review_allowed"] != false || studRes["my_review"] != nil {
		t.Fatalf("expected my_review hidden when disabled, got %+v", studRes)
	}
	st, studDetail, _ := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d", srv.URL, quizID), sTok, nil)
	studDetailBytes, _ := json.Marshal(studDetail)
	if st != http.StatusOK || strings.Contains(string(studDetailBytes), `"correct_answer"`) {
		t.Fatalf("expected GET /quiz/{id} sanitized when review disabled: %s", string(studDetailBytes))
	}

	// Teacher enables review but hides correct_answer
	st, _, raw = doJSON(t, client, http.MethodPatch, fmt.Sprintf("%s/quiz/%d/settings", srv.URL, quizID), teacherTok, map[string]any{
		"allow_student_review": true,
		"show_correct_answers": false,
		"show_explanations":    false,
	})
	if st != http.StatusOK {
		t.Fatalf("patch settings failed (%d): %s", st, string(raw))
	}
	st, studRes2, _ := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), sTok, nil)
	if st != http.StatusOK || studRes2["review_allowed"] != true {
		t.Fatalf("expected review allowed, got %+v", studRes2)
	}
	revList := studRes2["my_review"].([]any)
	firstRev := revList[0].(map[string]any)
	if firstRev["correct"] != false || firstRev["correct_answer"] != nil || firstRev["explanation_html"] != nil {
		t.Fatalf("expected correctness visible without leaking correct_answer or explanation: %+v", firstRev)
	}

	// Teacher enables correct_answer + explanations
	st, _, _ = doJSON(t, client, http.MethodPatch, fmt.Sprintf("%s/quiz/%d/settings", srv.URL, quizID), teacherTok, map[string]any{
		"show_correct_answers": true,
		"show_explanations":    true,
	})
	if st != http.StatusOK {
		t.Fatalf("patch settings 2 failed: %d", st)
	}
	st, studRes3, _ := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), sTok, nil)
	revList3 := studRes3["my_review"].([]any)
	firstRev3 := revList3[0].(map[string]any)
	if int(firstRev3["correct_answer"].(float64)) != 10 || firstRev3["explanation"] != "Sum is ten" {
		t.Fatalf("expected correct_answer 10 and explanation, got %+v", firstRev3)
	}
}

func TestAdminCoHostAndOverview(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	adminTok, _ := registerAndLogin(t, client, srv.URL, "super@example.com", "pass1234", "admin", "Super Admin", "test-admin-key")
	teacherTok, _ := registerAndLogin(t, client, srv.URL, "owner@example.com", "pass1234", "teacher", "Owner Teach", "")
	sTok, _ := registerAndLogin(t, client, srv.URL, "learner@example.com", "pass1234", "student", "Learner One", "")

	st, createBody, _ := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "Teacher Hosted Event",
		"quiz_json": map[string]any{
			"duration":  60,
			"questions": []any{map[string]any{"id": 1, "text": "1+1?", "type": "numeric", "points": 5, "correct_answer": 2}},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create quiz failed: %d", st)
	}
	channelCode := createBody["channel_code"].(string)

	teacherWS := dialTestWS(t, wsBase, channelCode, teacherTok)
	defer teacherWS.Close()
	readMsgOfType(t, teacherWS, sockets.MsgTypeRoomJoined)

	// Admin connects to Teacher's room as co-host without disconnecting teacher
	adminWS := dialTestWS(t, wsBase, channelCode, adminTok)
	defer adminWS.Close()
	adminJoin := readMsgOfType(t, adminWS, sockets.MsgTypeRoomJoined)
	if adminJoin["is_host"] != true {
		t.Fatalf("expected admin is_host=true, got %+v", adminJoin)
	}

	st, _, _ = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", sTok, map[string]any{"channel_code": channelCode})
	if st != http.StatusOK {
		t.Fatalf("student join failed: %d", st)
	}
	sWS := dialTestWS(t, wsBase, channelCode, sTok)
	defer sWS.Close()
	readMsgOfType(t, sWS, sockets.MsgTypeRoomJoined)

	// Consume initial students_update emitted on host connect, then expect 1 student after sWS joins
	waitStudentCount := func(conn *websocket.Conn, want int) {
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			upd := readMsgOfType(t, conn, sockets.MsgTypeStudentsUpd)
			if list, ok := upd["students"].([]any); ok && len(list) == want {
				return
			}
		}
		t.Fatalf("timed out waiting for %d students in students_update", want)
	}
	waitStudentCount(teacherWS, 1)
	waitStudentCount(adminWS, 1)

	// Admin overview + live rooms + audit logs
	st, ov, raw := doJSON(t, client, http.MethodGet, srv.URL+"/admin/overview", adminTok, nil)
	if st != http.StatusOK || int(ov["live"].(map[string]any)["rooms"].(float64)) != 1 {
		t.Fatalf("unexpected /admin/overview (%d): %s", st, string(raw))
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/admin/rooms/live", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	liveResp, err := client.Do(req)
	if err != nil || liveResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/rooms/live failed: err=%v status=%v", err, liveResp)
	}
	defer liveResp.Body.Close()
	var liveRooms []map[string]any
	if err := json.NewDecoder(liveResp.Body).Decode(&liveRooms); err != nil || len(liveRooms) != 1 || int(liveRooms[0]["connected_hosts"].(float64)) != 2 {
		t.Fatalf("expected 1 live room with 2 hosts, got %+v", liveRooms)
	}
}

func uploadTestFile(t *testing.T, client *http.Client, url, token, filename string, content []byte) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("write part: %v", err)
	}
	_ = writer.Close()

	req, _ := http.NewRequest(http.MethodPost, url, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	defer resp.Body.Close()
	var parsed map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&parsed)
	return resp.StatusCode, parsed
}

func TestMediaUploadServeAndSVGSafety(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "mediaman@example.com", "pass1234", "teacher", "Media Teach", "")
	sTok, _ := registerAndLogin(t, client, srv.URL, "mediastud@example.com", "pass1234", "student", "Media Stud", "")

	// Minimal valid PNG header
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R'}
	st, pngAsset := uploadTestFile(t, client, srv.URL+"/media/upload", teacherTok, "diagram.png", pngBytes)
	if st != http.StatusCreated || pngAsset["media_kind"] != "image" {
		t.Fatalf("expected png upload 201, got %d %+v", st, pngAsset)
	}

	// Serve PNG checks nosniff
	pngResp, err := client.Get(srv.URL + pngAsset["url"].(string))
	if err != nil || pngResp.StatusCode != http.StatusOK || pngResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected 200 PNG with nosniff, err=%v resp=%v", err, pngResp)
	}
	pngResp.Body.Close()

	// SVG upload gets CSP sandbox header
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><circle cx="5" cy="5" r="4"/></svg>`)
	st, svgAsset := uploadTestFile(t, client, srv.URL+"/media/upload", teacherTok, "chart.svg", svgBytes)
	if st != http.StatusCreated || svgAsset["media_kind"] != "svg" {
		t.Fatalf("expected svg upload 201, got %d %+v", st, svgAsset)
	}
	svgResp, err := client.Get(srv.URL + svgAsset["url"].(string))
	if err != nil || svgResp.StatusCode != http.StatusOK || !strings.Contains(svgResp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("expected sandboxed CSP for svg, err=%v hdr=%q", err, svgResp.Header.Get("Content-Security-Policy"))
	}
	bodyBytes, _ := io.ReadAll(svgResp.Body)
	svgResp.Body.Close()
	if !strings.Contains(string(bodyBytes), "<circle") {
		t.Fatalf("unexpected svg body: %s", string(bodyBytes))
	}

	// PDF upload works
	st, pdfAsset := uploadTestFile(t, client, srv.URL+"/media/upload", teacherTok, "handout.pdf", []byte("%PDF-1.4\n%test"))
	if st != http.StatusCreated || pdfAsset["media_kind"] != "pdf" {
		t.Fatalf("expected pdf upload 201, got %d %+v", st, pdfAsset)
	}

	// Student blocked from uploading, unsupported file rejected for teacher
	st, _ = uploadTestFile(t, client, srv.URL+"/media/upload", sTok, "cheat.png", pngBytes)
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for student media upload, got %d", st)
	}
	st, _ = uploadTestFile(t, client, srv.URL+"/media/upload", teacherTok, "payload.exe", []byte("MZ\x90\x00"))
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 for exe upload, got %d", st)
	}

	// Delete media works and subsequent GET returns 404
	st, _, _ = doJSON(t, client, http.MethodDelete, srv.URL+"/media/"+pngAsset["uuid"].(string), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("delete media failed: %d", st)
	}
	afterDel, _ := client.Get(srv.URL + pngAsset["url"].(string))
	if afterDel.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDel.StatusCode)
	}
	afterDel.Body.Close()
}

func TestLegacyEventResultReviewFallback(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "legacyteach@example.com", "pass1234", "teacher", "Legacy Teach", "")
	sTok, sID := registerAndLogin(t, client, srv.URL, "legacystud@example.com", "pass1234", "student", "Legacy Stud", "")

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "Legacy Graded Quiz",
		"quiz_json": map[string]any{
			"duration": 60,
			"settings": map[string]any{
				"allow_student_review": true,
				"show_correct_answers": true,
				"show_explanations":    true,
			},
			"questions": []any{
				map[string]any{
					"id": 1, "text": "Capital of France?", "type": "mcq", "points": 5,
					"options": []any{
						map[string]any{"option": "London", "correct": false},
						map[string]any{"option": "Paris", "correct": true},
					},
				},
				map[string]any{
					"id": 2, "text": "3 * 3?", "type": "numeric", "points": 4, "correct_answer": 9,
				},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create quiz failed (%d): %s", st, string(raw))
	}
	quizID := uint(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	// Insert legacy EventResult lacking student_answer, correct_answer, and unanswered in question_breakdown
	legacyExtraBytes, _ := json.Marshal(map[string]any{
		"answers": map[string]any{
			"1": map[string]any{"question_id": 1, "answer": []string{"Paris"}, "timestamp": 12000},
		},
		"correct_count":   1,
		"wrong_count":     1,
		"total_questions": 2,
		"question_breakdown": []any{
			map[string]any{
				"question_id":     1,
				"text":            "Capital of France?",
				"type":            "mcq",
				"correct":         true,
				"points_earned":   5,
				"points_possible": 5,
			},
			map[string]any{
				"question_id":     2,
				"text":            "3 * 3?",
				"type":            "numeric",
				"correct":         false,
				"points_earned":   0,
				"points_possible": 4,
			},
		},
	})
	legacyJSON := datatypes.JSON(legacyExtraBytes)
	if err := db.DB.Create(&models.EventResult{
		UserID:        sID,
		QuizEventID:   quizID,
		ExpScore:      5,
		ExtraInfoJson: &legacyJSON,
	}).Error; err != nil {
		t.Fatalf("seed legacy result failed: %v", err)
	}

	st, resBody, raw := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), sTok, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /quiz/{id}/results failed (%d): %s", st, string(raw))
	}
	revList, ok := resBody["my_review"].([]any)
	if !ok || len(revList) != 2 {
		t.Fatalf("expected 2 review items, got %s", string(raw))
	}

	q1 := revList[0].(map[string]any)
	if q1["unanswered"] != false || q1["student_answer"] == nil || q1["correct_answer"] == nil {
		t.Fatalf("q1 legacy backfill failed: %+v", q1)
	}
	if sArr := q1["student_answer"].([]any); len(sArr) != 1 || sArr[0] != "Paris" {
		t.Fatalf("expected student_answer ['Paris'], got %+v", q1["student_answer"])
	}
	if cArr := q1["correct_answer"].([]any); len(cArr) != 1 || cArr[0] != "Paris" {
		t.Fatalf("expected correct_answer ['Paris'], got %+v", q1["correct_answer"])
	}

	q2 := revList[1].(map[string]any)
	if q2["unanswered"] != true || int(q2["correct_answer"].(float64)) != 9 {
		t.Fatalf("q2 legacy backfill failed (expected unanswered=true & correct_answer=9): %+v", q2)
	}
}

func TestAdvancedQuestionTypesAndGrading(t *testing.T) {
	quizData := map[string]any{
		"event_start_time": int64(10000),
		"questions": []any{
			map[string]any{
				"id": float64(1), "text": "Earth is round?", "type": "true_false", "points": float64(4),
				"negative_points": float64(1),
				"options": []any{
					map[string]any{"option": "True", "correct": true},
					map[string]any{"option": "False", "correct": false},
				},
			},
			map[string]any{
				"id": float64(2), "text": "Capital of Japan?", "type": "short_answer", "points": float64(5),
				"accepted_answers": []any{"Tokyo", "Tokyo City"},
				"case_sensitive":   false,
			},
			map[string]any{
				"id": float64(3), "text": "Color regex", "type": "short_answer", "points": float64(3),
				"accepted_answers": []any{"^colou?r$"},
				"use_regex":        true,
			},
			map[string]any{
				"id": float64(4), "text": "Pi approx", "type": "numeric", "points": float64(6),
				"correct_answer": float64(3.14),
				"tolerance":      float64(0.05),
			},
			map[string]any{
				"id": float64(5), "text": "Primes (partial credit)", "type": "msq", "points": float64(4),
				"partial_credit": true,
				"options": []any{
					map[string]any{"option": "2", "correct": true},
					map[string]any{"option": "3", "correct": true},
					map[string]any{"option": "4", "correct": false},
				},
			},
			map[string]any{
				"id": float64(6), "text": "Skipped negative test", "type": "mcq", "points": float64(5),
				"negative_points": float64(2),
				"options": []any{
					map[string]any{"option": "A", "correct": true},
					map[string]any{"option": "B", "correct": false},
				},
			},
		},
	}

	// Case 1: Wrong T/F (-1), right short answer (+5), regex match (+3), numeric within tol (+6), 1/2 partial MSQ (+2), skipped Q6 (0, no negative penalty) = 15
	answers := map[int]utils.QuizAnswer{
		1: {QuestionID: 1, Answer: []any{"False"}, Timestamp: 11000},
		2: {QuestionID: 2, Answer: "  tokyo ", Timestamp: 12000},
		3: {QuestionID: 3, Answer: "Colour", Timestamp: 13000},
		4: {QuestionID: 4, Answer: 3.16, Timestamp: 14000},
		5: {QuestionID: 5, Answer: []any{"2"}, Timestamp: 15000},
	}
	score, analytics := utils.CalculateResults(answers, quizData)
	if score != 15 {
		t.Fatalf("expected score 15 (-1 + 5 + 3 + 6 + 2 + 0), got %d (%+v)", score, analytics)
	}
}

func TestDraftEditCloneAndQuestionBank(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "bankteach@example.com", "pass1234", "teacher", "Bank Teach", "")
	sTok, _ := registerAndLogin(t, client, srv.URL, "bankstud@example.com", "pass1234", "student", "Bank Stud", "")

	// Create as draft (no room created yet)
	st, draftBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "CS101 Draft",
		"status":          "draft",
		"course":          "CS101",
		"tags":            "midterm,algo",
		"access_passcode": "SEC99",
		"quiz_json": map[string]any{
			"duration":  60,
			"questions": []any{map[string]any{"id": 1, "text": "2+2?", "type": "numeric", "points": 5, "correct_answer": 4}},
		},
	})
	if st != http.StatusCreated || draftBody["status"] != "draft" || draftBody["channel_code"] != "" {
		t.Fatalf("expected draft quiz without channel_code, got %d %s", st, string(raw))
	}
	quizID := int(draftBody["quiz_event"].(map[string]any)["ID"].(float64))

	// Edit draft and publish
	st, updBody, raw := doJSON(t, client, http.MethodPut, fmt.Sprintf("%s/quiz/%d", srv.URL, quizID), teacherTok, map[string]any{
		"quiz_event_name": "CS101 Published",
		"publish":         true,
		"course":          "CS101",
		"tags":            "midterm,algo",
		"access_passcode": "SEC99",
		"quiz_json": map[string]any{
			"duration":  90,
			"questions": []any{map[string]any{"id": 1, "text": "3+3?", "type": "numeric", "points": 5, "correct_answer": 6}},
		},
	})
	if st != http.StatusOK || updBody["status"] != "pending" || updBody["channel_code"] == "" {
		t.Fatalf("publish draft failed (%d): %s", st, string(raw))
	}

	// Clone quiz
	st, cloneBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/clone", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusCreated || cloneBody["channel_code"] == "" {
		t.Fatalf("clone quiz failed (%d): %s", st, string(raw))
	}

	// Question Bank Create / List / Delete
	st, qbCreated, raw := doJSON(t, client, http.MethodPost, srv.URL+"/question-bank", teacherTok, map[string]any{
		"title":  "Binary Search Time Complexity",
		"course": "CS101",
		"tags":   "algo,complexity",
		"question_json": map[string]any{
			"type":   "mcq",
			"text":   "What is binary search worst-case complexity?",
			"points": 4,
			"options": []any{
				map[string]any{"option": "O(log n)", "correct": true},
				map[string]any{"option": "O(n)", "correct": false},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create bank item failed (%d): %s", st, string(raw))
	}
	bankID := int(qbCreated["ID"].(float64))

	// Student blocked from question bank
	st, _, _ = doJSON(t, client, http.MethodGet, srv.URL+"/question-bank", sTok, nil)
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for student on /question-bank, got %d", st)
	}

	st, _, _ = doJSON(t, client, http.MethodDelete, fmt.Sprintf("%s/question-bank/%d", srv.URL, bankID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("delete bank item failed: %d", st)
	}
}

func TestPhase5LiveControlsAndRecovery(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "p5host@example.com", "pass1234", "teacher", "P5 Host", "")
	sTok, _ := registerAndLogin(t, client, srv.URL, "p5stud@example.com", "pass1234", "student", "P5 Stud", "")

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "Phase 5 Live Room",
		"access_passcode": "PASS123",
		"quiz_json": map[string]any{
			"duration": 60,
			"settings": map[string]any{
				"pacing_mode":          "host_paced",
				"allow_student_review": true,
				"track_tab_switches":   true,
			},
			"questions": []any{
				map[string]any{"id": 1, "text": "Q1", "type": "short_answer", "points": 5, "accepted_answers": []any{"go"}},
				map[string]any{"id": 2, "text": "Q2", "type": "numeric", "points": 5, "correct_answer": 42},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create failed (%d): %s", st, string(raw))
	}
	code := createBody["channel_code"].(string)
	quizID := int(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	// Wrong passcode fails with passcode_required=true; valid passcode succeeds
	st, failJoin, _ := doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", sTok, map[string]any{
		"channel_code": code,
		"passcode":     "WRONG",
	})
	if st != http.StatusForbidden || failJoin["passcode_required"] != true {
		t.Fatalf("expected 403 passcode_required=true, got %d %+v", st, failJoin)
	}
	st, _, raw = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", sTok, map[string]any{
		"channel_code": code,
		"passcode":     "PASS123",
	})
	if st != http.StatusOK {
		t.Fatalf("join with valid passcode failed (%d): %s", st, string(raw))
	}

	teacherWS := dialTestWS(t, wsBase, code, teacherTok)
	defer teacherWS.Close()
	readMsgOfType(t, teacherWS, sockets.MsgTypeRoomJoined)

	sWS := dialTestWS(t, wsBase, code, sTok)
	readMsgOfType(t, sWS, sockets.MsgTypeRoomJoined)

	st, _, _ = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("start failed: %d", st)
	}
	readMsgOfType(t, sWS, sockets.MsgTypeQuizStarted)
	readMsgOfType(t, teacherWS, sockets.MsgTypeQuizStarted)

	// Extend timer +30s
	st, extBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/extend", srv.URL, quizID), teacherTok, map[string]any{
		"extra_seconds": 30,
	})
	if st != http.StatusOK || extBody["status"] != "extended" {
		t.Fatalf("extend failed (%d): %s", st, string(raw))
	}
	readMsgOfType(t, sWS, sockets.MsgTypeTimerExtended)

	// Host advances to question_index=1 (Q2)
	st, advBody, _ := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/advance", srv.URL, quizID), teacherTok, map[string]any{
		"question_index": 1,
	})
	if st != http.StatusOK || int(advBody["question_index"].(float64)) != 1 {
		t.Fatalf("advance failed: %d %+v", st, advBody)
	}
	readMsgOfType(t, sWS, sockets.MsgTypeQuestionChanged)

	// Host announcement & student integrity violation + answer Q1
	_ = teacherWS.WriteJSON(map[string]any{"type": sockets.MsgTypeAnnouncement, "payload": map[string]any{"message": "5 mins left"}})
	ann := readMsgOfType(t, sWS, sockets.MsgTypeAnnouncement)
	if ann["message"] != "5 mins left" {
		t.Fatalf("unexpected announcement: %+v", ann)
	}

	_ = sWS.WriteJSON(map[string]any{"type": sockets.MsgTypeIntegrityEvent, "payload": map[string]any{"kind": "tab_switch"}})
	alert := readMsgOfType(t, teacherWS, sockets.MsgTypeIntegrityAlert)
	if int(alert["count"].(float64)) != 1 {
		t.Fatalf("expected violation count 1, got %+v", alert)
	}

	_ = sWS.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": "Go"}})
	readMsgOfType(t, sWS, sockets.MsgTypeAnswerAck)

	// Simulate server restart: wipe in-memory rooms and sessions, then recover from DB
	_ = sWS.Close()
	_ = teacherWS.Close()
	socManager.GetManager().Reset()
	sockets.GetSessionStore().ClearAll()
	sockets.RestoreActiveRoomsFromDB()

	// Reconnect student WS and confirm saved_answers & current_question_index survived restart
	sWS2 := dialTestWS(t, wsBase, code, sTok)
	defer sWS2.Close()
	rejoined := readMsgOfType(t, sWS2, sockets.MsgTypeRoomJoined)
	if int(rejoined["current_question_index"].(float64)) != 1 {
		t.Fatalf("expected recovered question index 1, got %+v", rejoined)
	}
	savedMap, ok := rejoined["saved_answers"].(map[string]any)
	if !ok || savedMap["1"] == nil {
		t.Fatalf("expected saved answer for Q1 after restart, got %+v", rejoined["saved_answers"])
	}

	// Student submits early and post-submit answer edit is blocked
	_ = sWS2.WriteJSON(map[string]any{"type": sockets.MsgTypeSubmitQuiz, "payload": map[string]any{}})
	readMsgOfType(t, sWS2, sockets.MsgTypeSubmissionConf)

	_ = sWS2.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 2, "answer": 42}})
	errMsg := readMsgOfType(t, sWS2, "error")
	if errMsg["code"] != "ALREADY_SUBMITTED" {
		t.Fatalf("expected ALREADY_SUBMITTED error after submit, got %+v", errMsg)
	}

	st, _, raw = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("end quiz after recovery failed (%d): %s", st, string(raw))
	}

	st, resBody, _ := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("get results failed: %d", st)
	}
	qStats := resBody["question_stats"].(map[string]any)
	if qStats["1"].(map[string]any)["difficulty_index"].(float64) != 1.0 {
		t.Fatalf("expected Q1 difficulty_index 1.0, got %+v", qStats["1"])
	}
}

func TestHighConcurrencyRoomAndCacheRace(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "racet@example.com", "pass1234", "teacher", "Race Host", "")

	const numStudents = 40
	type stud struct {
		tok string
		uid uint
		ws  *websocket.Conn
	}
	students := make([]stud, numStudents)
	for i := 0; i < numStudents; i++ {
		tok, uid := registerAndLogin(t, client, srv.URL, fmt.Sprintf("races%d@example.com", i), "pass1234", "student", fmt.Sprintf("Race Stud %d", i), "")
		students[i] = stud{tok: tok, uid: uid}
	}

	// Verify auth user cache invalidation on profile update
	st, p0, _ := doJSON(t, client, http.MethodGet, srv.URL+"/user/profile", students[0].tok, nil)
	if st != http.StatusOK || p0["user_details"].(map[string]any)["full_name"] != "Race Stud 0" {
		t.Fatalf("unexpected initial profile (%d): %+v", st, p0)
	}
	st, _, _ = doJSON(t, client, http.MethodPatch, srv.URL+"/user/profile", students[0].tok, map[string]any{
		"full_name": "Race Stud Updated",
	})
	if st != http.StatusOK {
		t.Fatalf("profile patch failed: %d", st)
	}
	st, p1, _ := doJSON(t, client, http.MethodGet, srv.URL+"/user/profile", students[0].tok, nil)
	if st != http.StatusOK || p1["user_details"].(map[string]any)["full_name"] != "Race Stud Updated" {
		t.Fatalf("cache invalidation failed after profile patch (%d): %+v", st, p1)
	}

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "Race Stress Quiz",
		"quiz_json": map[string]any{
			"duration": 120,
			"settings": map[string]any{
				"allow_student_review": false,
			},
			"questions": []any{
				map[string]any{"id": 1, "text": "1+1?", "type": "numeric", "points": 5, "correct_answer": 2},
				map[string]any{"id": 2, "text": "Go?", "type": "short_answer", "points": 5, "accepted_answers": []any{"go"}},
			},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create failed (%d): %s", st, string(raw))
	}
	code := createBody["channel_code"].(string)
	quizID := int(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	// Verify quiz settings cache invalidation
	st, _, _ = doJSON(t, client, http.MethodPatch, fmt.Sprintf("%s/quiz/%d/settings", srv.URL, quizID), teacherTok, map[string]any{
		"allow_student_review": true,
	})
	if st != http.StatusOK {
		t.Fatalf("settings patch failed: %d", st)
	}
	st, qDetail, _ := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d", srv.URL, quizID), students[0].tok, nil)
	if st != http.StatusOK || qDetail["settings"].(map[string]any)["allow_student_review"] != true {
		t.Fatalf("quiz settings cache invalidation failed (%d): %+v", st, qDetail)
	}

	// Join & connect WebSockets
	teacherWS := dialTestWS(t, wsBase, code, teacherTok)
	defer teacherWS.Close()
	go func() {
		for {
			if _, _, err := teacherWS.ReadMessage(); err != nil {
				return
			}
		}
	}()

	for i := 0; i < numStudents; i++ {
		st, _, raw = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", students[i].tok, map[string]any{"channel_code": code})
		if st != http.StatusOK {
			t.Fatalf("join failed for student %d (%d): %s", i, st, string(raw))
		}
		students[i].ws = dialTestWS(t, wsBase, code, students[i].tok)
		readMsgOfType(t, students[i].ws, sockets.MsgTypeRoomJoined)
	}

	st, _, raw = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("start failed (%d): %s", st, string(raw))
	}
	for i := 0; i < numStudents; i++ {
		readMsgOfType(t, students[i].ws, sockets.MsgTypeQuizStarted)
	}

	// Concurrently blast HTTP reads + WS answers while host announces & pauses/resumes
	var wg sync.WaitGroup
	for i := 0; i < numStudents; i++ {
		wg.Add(1)
		go func(idx int, s stud) {
			defer wg.Done()
			doneAck := make(chan struct{})
			go func() {
				defer close(doneAck)
				acks := 0
				for acks < 4 {
					var frame map[string]any
					if err := s.ws.ReadJSON(&frame); err != nil {
						return
					}
					if frame["type"] == sockets.MsgTypeAnswerAck {
						acks++
					}
				}
			}()

			for step := 0; step < 5; step++ {
				if step == 2 {
					_ = s.ws.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": 2}})
					_ = s.ws.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 2, "answer": "go"}})
					_ = s.ws.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 1, "answer": 2}})
					_ = s.ws.WriteJSON(map[string]any{"type": "answer", "payload": map[string]any{"question_id": 2, "answer": "go"}})
				}
				req1, _ := http.NewRequest(http.MethodGet, srv.URL+"/user/profile", nil)
				req1.Header.Set("Authorization", "Bearer "+s.tok)
				if resp, err := client.Do(req1); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				req2, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/quiz/%d", srv.URL, quizID), nil)
				req2.Header.Set("Authorization", "Bearer "+s.tok)
				if resp, err := client.Do(req2); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
			select {
			case <-doneAck:
			case <-time.After(10 * time.Second):
				t.Errorf("student %d timed out waiting for answer_ack", idx)
			}
			_ = s.ws.Close()
		}(i, students[i])
	}

	_ = teacherWS.WriteJSON(map[string]any{
		"type":    sockets.MsgTypeAnnouncement,
		"payload": map[string]any{"message": "Halfway check!"},
	})
	wg.Wait()

	st, _, raw = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("end quiz failed (%d): %s", st, string(raw))
	}

	st, resBody, raw := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("results failed (%d): %s", st, string(raw))
	}
	if int(resBody["total_participants"].(float64)) != numStudents {
		t.Fatalf("expected %d graded participants, got %+v", numStudents, resBody["total_participants"])
	}
}

func TestCORSWildcardAndExactOrigins(t *testing.T) {
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://quizzer.example.com/, https://*.vercel.app, https://*.example.com")
	handler := NewRouter()

	allowedCases := []struct {
		method string
		origin string
		want   int
	}{
		{http.MethodGet, "https://quizzer.example.com", http.StatusOK},
		{http.MethodGet, "https://quizzer-git-main-demo.vercel.app", http.StatusOK},
		{http.MethodGet, "https://pr-42.quizzer.vercel.app", http.StatusOK},
		{http.MethodGet, "https://app.example.com", http.StatusOK},
		{http.MethodOptions, "https://preview-123.vercel.app", http.StatusNoContent},
	}

	for _, tc := range allowedCases {
		req := httptest.NewRequest(tc.method, "/health", nil)
		req.Header.Set("Origin", tc.origin)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != tc.want {
			t.Fatalf("%s origin %q: expected status %d, got %d", tc.method, tc.origin, tc.want, rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
			t.Fatalf("%s origin %q: expected Access-Control-Allow-Origin=%q, got %q", tc.method, tc.origin, tc.origin, got)
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Fatalf("%s origin %q: expected Vary: Origin header, got %q", tc.method, tc.origin, rec.Header().Get("Vary"))
		}
	}

	rejectedOrigins := []string{
		"https://evil.com",
		"https://evilvercel.app",
		"https://evil.com/.vercel.app",
		"https://evil.com?.vercel.app",
		"https://evil.com@.vercel.app",
		"https://evil.com:443.vercel.app",
		"http://preview.vercel.app",
		"https://.vercel.app",
		"https://..vercel.app",
		"https://vercel.app",
		"https://example.com",
	}

	for _, origin := range rejectedOrigins {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("spoofed/disallowed origin %q should be rejected, but got Access-Control-Allow-Origin=%q", origin, got)
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Fatalf("disallowed origin %q: expected Vary: Origin header", origin)
		}
	}
}
