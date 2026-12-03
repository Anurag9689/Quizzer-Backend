package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/websocket"
)

func setupTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	tmpDir := t.TempDir()
	t.Setenv("DB_DRIVER", "sqlite")
	t.Setenv("SQLITE_PATH", filepath.Join(tmpDir, "quizzer_test.db"))
	t.Setenv("QUIZ_JSONS_DIR", filepath.Join(tmpDir, "quiz_jsons"))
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
