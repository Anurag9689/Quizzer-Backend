package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type userCred struct {
	ID    uint
	Email string
	Token string
}

type benchResult struct {
	Name        string
	Total       int64
	Errors      int64
	Elapsed     time.Duration
	RPS         float64
	P50Ms       float64
	P95Ms       float64
	P99Ms       float64
	MaxMs       float64
	StatusCodes map[int]int64
	Extra       string
}

func (r benchResult) printSummary() {
	fmt.Printf("\n[%s]\n", r.Name)
	fmt.Printf("  Total: %d | Errors: %d | Elapsed: %s | Throughput: %.1f req/s\n",
		r.Total, r.Errors, r.Elapsed.Round(time.Millisecond), r.RPS)
	fmt.Printf("  Latency (ms): p50=%.3f | p95=%.3f | p99=%.3f | max=%.3f\n",
		r.P50Ms, r.P95Ms, r.P99Ms, r.MaxMs)
	if len(r.StatusCodes) > 0 {
		codes := make([]int, 0, len(r.StatusCodes))
		for k := range r.StatusCodes {
			codes = append(codes, k)
		}
		sort.Ints(codes)
		parts := make([]string, 0, len(codes))
		for _, c := range codes {
			parts = append(parts, fmt.Sprintf("%d:%d", c, r.StatusCodes[c]))
		}
		fmt.Printf("  Statuses: %s\n", strings.Join(parts, ", "))
	}
	if r.Extra != "" {
		fmt.Printf("  Extra: %s\n", r.Extra)
	}
}

func summarizeLatenciesUs(name string, lats []int64, errorsCount int64, elapsed time.Duration, codes map[int]int64, extra string) benchResult {
	total := int64(len(lats)) + errorsCount
	res := benchResult{
		Name:        name,
		Total:       total,
		Errors:      errorsCount,
		Elapsed:     elapsed,
		StatusCodes: codes,
		Extra:       extra,
	}
	if elapsed > 0 {
		res.RPS = float64(len(lats)) / elapsed.Seconds()
	}
	if len(lats) == 0 {
		return res
	}
	sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
	pct := func(p float64) float64 {
		idx := int(math.Ceil(p*float64(len(lats)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(lats) {
			idx = len(lats) - 1
		}
		return float64(lats[idx]) / 1000.0
	}
	res.P50Ms = pct(0.50)
	res.P95Ms = pct(0.95)
	res.P99Ms = pct(0.99)
	res.MaxMs = float64(lats[len(lats)-1]) / 1000.0
	return res
}

func doJSONReq(client *http.Client, method, fullURL, token string, body any) (int, map[string]any, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, fullURL, bodyReader)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, nil, err
	}
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	return resp.StatusCode, decoded, raw, nil
}

func registerUser(client *http.Client, baseURL, email, password, role, fullName, adminKey string) (userCred, error) {
	status, regRes, raw, err := doJSONReq(client, http.MethodPost, baseURL+"/register", "", map[string]any{
		"email":     email,
		"password":  password,
		"role":      role,
		"full_name": fullName,
		"admin_key": adminKey,
	})
	if err != nil {
		return userCred{}, err
	}
	if status != http.StatusOK {
		return userCred{}, fmt.Errorf("register %s failed (%d): %s", email, status, string(raw))
	}
	otp, _ := regRes["otp"].(string)
	if otp == "" {
		return userCred{}, fmt.Errorf("missing dev otp for %s (ensure SEND_OTP_FLAG=no)", email)
	}

	status, verRes, raw, err := doJSONReq(client, http.MethodPost, baseURL+"/verify-email", "", map[string]any{
		"email": email,
		"otp":   otp,
	})
	if err != nil {
		return userCred{}, err
	}
	if status != http.StatusCreated {
		return userCred{}, fmt.Errorf("verify %s failed (%d): %s", email, status, string(raw))
	}
	tok, _ := verRes["token"].(string)
	uMap, _ := verRes["user"].(map[string]any)
	uid, _ := uMap["ID"].(float64)
	if tok == "" || uid == 0 {
		return userCred{}, fmt.Errorf("missing token/ID in verify response for %s", email)
	}
	return userCred{
		ID:    uint(uid),
		Email: email,
		Token: tok,
	}, nil
}

func registerStudentPool(client *http.Client, baseURL, prefix string, count int) ([]userCred, error) {
	students := make([]userCred, count)
	var idx atomic.Int64
	var firstErr error
	var errOnce sync.Once
	workers := runtime.GOMAXPROCS(0)
	if workers < 8 {
		workers = 8
	}
	if count < workers {
		workers = count
	}
	if workers < 1 {
		workers = 1
	}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(idx.Add(1) - 1)
				if i >= count {
					return
				}
				email := fmt.Sprintf("%s_%d@example.com", prefix, i)
				cred, err := registerUser(client, baseURL, email, "pass1234", "student", fmt.Sprintf("Load Student %d", i), "")
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				students[i] = cred
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return students, nil
}

func createSampleQuiz(client *http.Client, baseURL, teacherToken, name string) (uint, string, error) {
	status, res, raw, err := doJSONReq(client, http.MethodPost, baseURL+"/quiz", teacherToken, map[string]any{
		"quiz_event_name": name,
		"course":          "LOAD101",
		"quiz_json": map[string]any{
			"duration": 300,
			"settings": map[string]any{
				"allow_student_review": true,
				"show_correct_answers": true,
				"show_leaderboard":     true,
			},
			"questions": []any{
				map[string]any{
					"id": 1, "type": "mcq", "text": "Capital of France?", "points": 2,
					"options": []any{
						map[string]any{"option": "Paris", "correct": true},
						map[string]any{"option": "Lyon", "correct": false},
					},
				},
				map[string]any{
					"id": 2, "type": "msq", "text": "Even numbers?", "points": 2,
					"options": []any{
						map[string]any{"option": "2", "correct": true},
						map[string]any{"option": "3", "correct": false},
						map[string]any{"option": "4", "correct": true},
					},
				},
				map[string]any{
					"id": 3, "type": "numeric", "text": "21 * 2 = ?", "points": 2, "correct_answer": 42,
				},
				map[string]any{
					"id": 4, "type": "short_answer", "text": "Language of this backend?", "points": 2,
					"accepted_answers": []any{"go", "golang"},
				},
				map[string]any{
					"id": 5, "type": "true_false", "text": "Earth orbits the Sun.", "points": 2,
					"options": []any{
						map[string]any{"option": "True", "correct": true},
						map[string]any{"option": "False", "correct": false},
					},
				},
			},
		},
	})
	if err != nil {
		return 0, "", err
	}
	if status != http.StatusCreated {
		return 0, "", fmt.Errorf("create quiz failed (%d): %s", status, string(raw))
	}
	code, _ := res["channel_code"].(string)
	ev, _ := res["quiz_event"].(map[string]any)
	qid, _ := ev["ID"].(float64)
	if qid == 0 || code == "" {
		return 0, "", fmt.Errorf("invalid create quiz response: %s", string(raw))
	}
	return uint(qid), code, nil
}

func runHTTPBenchmark(name string, client *http.Client, concurrency int, duration time.Duration, reqFactory func(workerID, iter int) (*http.Request, error)) benchResult {
	type workerOut struct {
		lats   []int64
		errors int64
		codes  map[int]int64
	}
	outs := make([]workerOut, concurrency)
	stopAt := time.Now().Add(duration)
	startWall := time.Now()

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			lats := make([]int64, 0, 2048)
			codes := make(map[int]int64)
			var errs int64
			for iter := 0; time.Now().Before(stopAt); iter++ {
				req, err := reqFactory(workerID, iter)
				if err != nil {
					errs++
					continue
				}
				t0 := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					errs++
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				durUs := time.Since(t0).Microseconds()
				codes[resp.StatusCode]++
				if resp.StatusCode >= 400 {
					errs++
					continue
				}
				lats = append(lats, durUs)
			}
			outs[workerID] = workerOut{lats: lats, errors: errs, codes: codes}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(startWall)

	allLats := make([]int64, 0, concurrency*1024)
	var totalErrs int64
	mergedCodes := make(map[int]int64)
	for _, o := range outs {
		allLats = append(allLats, o.lats...)
		totalErrs += o.errors
		for c, cnt := range o.codes {
			mergedCodes[c] += cnt
		}
	}
	return summarizeLatenciesUs(name, allLats, totalErrs, elapsed, mergedCodes, "")
}

func runJoinStorm(client *http.Client, baseURL, code string, students []userCred) (benchResult, error) {
	bodyBytes, _ := json.Marshal(map[string]string{"channel_code": code})
	workers := 64
	if len(students) < workers {
		workers = len(students)
	}
	if workers < 1 {
		workers = 1
	}

	var idx atomic.Int64
	type workerOut struct {
		lats   []int64
		errors int64
		codes  map[int]int64
	}
	outs := make([]workerOut, workers)
	startWall := time.Now()
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			lats := make([]int64, 0, len(students)/workers+1)
			codes := make(map[int]int64)
			var errs int64
			for {
				i := int(idx.Add(1) - 1)
				if i >= len(students) {
					break
				}
				req, err := http.NewRequest(http.MethodPost, baseURL+"/quiz/join", bytes.NewReader(bodyBytes))
				if err != nil {
					errs++
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+students[i].Token)
				t0 := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					errs++
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				durUs := time.Since(t0).Microseconds()
				codes[resp.StatusCode]++
				if resp.StatusCode != http.StatusOK {
					errs++
					continue
				}
				lats = append(lats, durUs)
			}
			outs[wid] = workerOut{lats: lats, errors: errs, codes: codes}
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(startWall)

	allLats := make([]int64, 0, len(students))
	var totalErrs int64
	mergedCodes := make(map[int]int64)
	for _, o := range outs {
		allLats = append(allLats, o.lats...)
		totalErrs += o.errors
		for c, cnt := range o.codes {
			mergedCodes[c] += cnt
		}
	}
	return summarizeLatenciesUs(fmt.Sprintf("POST /quiz/join (%d concurrent students)", len(students)), allLats, totalErrs, elapsed, mergedCodes, ""), nil
}

func dialWSConn(wsURL string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		ReadBufferSize:   4096,
		WriteBufferSize:  4096,
	}
	conn, _, err := dialer.Dial(wsURL, nil)
	return conn, err
}

func wsEndpoint(baseURL, code, tok string) string {
	u, _ := url.Parse(baseURL)
	scheme := "ws"
	if u.Scheme == "https" {
		scheme = "wss"
	}
	return fmt.Sprintf("%s://%s/ws?channel_code=%s&token=%s", scheme, u.Host, url.QueryEscape(code), url.QueryEscape(tok))
}

func sampleAnswerPayload(qNum int) map[string]any {
	qid := (qNum % 5) + 1
	switch qid {
	case 1:
		return map[string]any{"question_id": 1, "answer": []string{"Paris"}}
	case 2:
		return map[string]any{"question_id": 2, "answer": []string{"2", "4"}}
	case 3:
		return map[string]any{"question_id": 3, "answer": 42}
	case 4:
		return map[string]any{"question_id": 4, "answer": "golang"}
	default:
		return map[string]any{"question_id": 5, "answer": []string{"True"}}
	}
}

func runWSStorm(client *http.Client, baseURL, code string, quizID uint, teacher userCred, students []userCred, answersPerStudent int) (benchResult, error) {
	tWS, err := dialWSConn(wsEndpoint(baseURL, code, teacher.Token))
	if err != nil {
		return benchResult{}, fmt.Errorf("teacher WS dial failed: %w", err)
	}
	defer tWS.Close()

	teacherDone := make(chan struct{})
	go func() {
		defer close(teacherDone)
		for {
			if _, _, rErr := tWS.ReadMessage(); rErr != nil {
				return
			}
		}
	}()

	type studentSession struct {
		conn    *websocket.Conn
		sentCh  chan time.Time
		started chan struct{}
		lats    []int64
		errs    int64
		done    chan struct{}
	}

	sessions := make([]*studentSession, len(students))
	dialErrs := int64(0)
	var dialMu sync.Mutex
	var dialWG sync.WaitGroup
	sem := make(chan struct{}, 64)

	for i, st := range students {
		dialWG.Add(1)
		go func(idx int, cred userCred) {
			defer dialWG.Done()
			sem <- struct{}{}
			conn, dErr := dialWSConn(wsEndpoint(baseURL, code, cred.Token))
			<-sem
			if dErr != nil {
				dialMu.Lock()
				dialErrs++
				dialMu.Unlock()
				return
			}
			sess := &studentSession{
				conn:    conn,
				sentCh:  make(chan time.Time, answersPerStudent+32),
				started: make(chan struct{}),
				lats:    make([]int64, 0, answersPerStudent),
				done:    make(chan struct{}),
			}
			sessions[idx] = sess

			go func() {
				defer close(sess.done)
				var startOnce sync.Once
				acks := 0
				for {
					_, msgBytes, rErr := conn.ReadMessage()
					if rErr != nil {
						return
					}
					var frame struct {
						Type string `json:"type"`
					}
					if json.Unmarshal(msgBytes, &frame) != nil {
						continue
					}
					switch frame.Type {
					case "start_quiz_event":
						startOnce.Do(func() { close(sess.started) })
					case "answer_ack":
						select {
						case t0 := <-sess.sentCh:
							sess.lats = append(sess.lats, time.Since(t0).Microseconds())
						default:
						}
						acks++
						if acks >= answersPerStudent {
							return
						}
					}
				}
			}()
		}(i, st)
	}
	dialWG.Wait()
	if dialErrs > 0 {
		for _, s := range sessions {
			if s != nil {
				_ = s.conn.Close()
			}
		}
		return benchResult{}, fmt.Errorf("%d student WS connections failed during dial", dialErrs)
	}

	status, _, raw, err := doJSONReq(client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", baseURL, quizID), teacher.Token, nil)
	if err != nil || status != http.StatusOK {
		for _, s := range sessions {
			if s != nil {
				_ = s.conn.Close()
			}
		}
		return benchResult{}, fmt.Errorf("start quiz failed (%d, %v): %s", status, err, string(raw))
	}

	for _, s := range sessions {
		select {
		case <-s.started:
		case <-time.After(10 * time.Second):
			return benchResult{}, fmt.Errorf("timed out waiting for start_quiz_event on student WS")
		}
	}

	startWall := time.Now()
	var sendWG sync.WaitGroup
	for _, s := range sessions {
		sendWG.Add(1)
		go func(sess *studentSession) {
			defer sendWG.Done()
			for a := 0; a < answersPerStudent; a++ {
				frame := map[string]any{
					"type":    "answer",
					"payload": sampleAnswerPayload(a),
				}
				sess.sentCh <- time.Now()
				if wErr := sess.conn.WriteJSON(frame); wErr != nil {
					sess.errs++
					return
				}
			}
		}(s)
	}
	sendWG.Wait()

	deadline := time.After(60 * time.Second)
	for _, s := range sessions {
		select {
		case <-s.done:
		case <-deadline:
			_ = s.conn.Close()
			return benchResult{}, fmt.Errorf("timed out waiting for answer_ack replies")
		}
	}
	elapsed := time.Since(startWall)

	for _, s := range sessions {
		_ = s.conn.Close()
	}

	status, _, raw, err = doJSONReq(client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", baseURL, quizID), teacher.Token, nil)
	if err != nil || status != http.StatusOK {
		return benchResult{}, fmt.Errorf("end quiz failed (%d, %v): %s", status, err, string(raw))
	}

	// Verify grading accuracy via GET /quiz/{id}/results
	status, resBody, raw, err := doJSONReq(client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results", baseURL, quizID), teacher.Token, nil)
	if err != nil || status != http.StatusOK {
		return benchResult{}, fmt.Errorf("get results failed (%d, %v): %s", status, err, string(raw))
	}
	totalPart, _ := resBody["total_participants"].(float64)
	extra := fmt.Sprintf("graded participants=%d/%d", int(totalPart), len(students))

	allLats := make([]int64, 0, len(students)*answersPerStudent)
	var totalErrs int64
	for _, s := range sessions {
		allLats = append(allLats, s.lats...)
		totalErrs += s.errs
	}
	if int(totalPart) != len(students) {
		totalErrs++
	}
	return summarizeLatenciesUs(
		fmt.Sprintf("WS Live Answers (%d students x %d answers)", len(students), answersPerStudent),
		allLats, totalErrs, elapsed, nil, extra,
	), nil
}

func runMixedLoad(client *http.Client, baseURL, code string, quizID uint, teacher userCred, students []userCred, concurrency int, duration time.Duration) (benchResult, error) {
	wsCount := len(students)
	if wsCount > 100 {
		wsCount = 100
	}
	tWS, err := dialWSConn(wsEndpoint(baseURL, code, teacher.Token))
	if err != nil {
		return benchResult{}, err
	}
	defer tWS.Close()
	go func() {
		for {
			if _, _, rErr := tWS.ReadMessage(); rErr != nil {
				return
			}
		}
	}()

	conns := make([]*websocket.Conn, 0, wsCount)
	startedChans := make([]chan struct{}, 0, wsCount)
	var ackCount atomic.Int64
	var wsErrs atomic.Int64

	for i := 0; i < wsCount; i++ {
		c, dErr := dialWSConn(wsEndpoint(baseURL, code, students[i].Token))
		if dErr != nil {
			wsErrs.Add(1)
			continue
		}
		conns = append(conns, c)
		ch := make(chan struct{})
		startedChans = append(startedChans, ch)
		go func(conn *websocket.Conn, startCh chan struct{}) {
			var once sync.Once
			for {
				_, msg, rErr := conn.ReadMessage()
				if rErr != nil {
					return
				}
				var frame struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(msg, &frame) == nil {
					if frame.Type == "start_quiz_event" {
						once.Do(func() { close(startCh) })
					} else if frame.Type == "answer_ack" {
						ackCount.Add(1)
					}
				}
			}
		}(c, ch)
	}

	if st, _, raw, err := doJSONReq(client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", baseURL, quizID), teacher.Token, nil); err != nil || st != http.StatusOK {
		for _, c := range conns {
			_ = c.Close()
		}
		return benchResult{}, fmt.Errorf("mixed start quiz failed (%d, %v): %s", st, err, string(raw))
	}
	for _, ch := range startedChans {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
		}
	}

	stopAt := time.Now().Add(duration)
	var wsWG sync.WaitGroup
	for idx, c := range conns {
		wsWG.Add(1)
		go func(id int, conn *websocket.Conn) {
			defer wsWG.Done()
			iter := 0
			for time.Now().Before(stopAt) {
				frame := map[string]any{
					"type":    "answer",
					"payload": sampleAnswerPayload(iter + id),
				}
				if wErr := conn.WriteJSON(frame); wErr != nil {
					wsErrs.Add(1)
					return
				}
				iter++
				time.Sleep(15 * time.Millisecond)
			}
		}(idx, c)
	}

	tokPool := students
	if len(tokPool) > 32 {
		tokPool = tokPool[:32]
	}
	profileURL := baseURL + "/user/profile"
	detailURL := fmt.Sprintf("%s/quiz/%d", baseURL, quizID)

	res := runHTTPBenchmark(
		fmt.Sprintf("Mixed HTTP (profile + quiz/%d) + %d live WS students", quizID, len(conns)),
		client, concurrency, duration,
		func(workerID, iter int) (*http.Request, error) {
			u := profileURL
			if (iter+workerID)%2 == 1 {
				u = detailURL
			}
			req, err := http.NewRequest(http.MethodGet, u, nil)
			if err != nil {
				return nil, err
			}
			tok := tokPool[(workerID+iter)%len(tokPool)].Token
			req.Header.Set("Authorization", "Bearer "+tok)
			return req, nil
		},
	)

	wsWG.Wait()
	for _, c := range conns {
		_ = c.Close()
	}
	_, _, _, _ = doJSONReq(client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", baseURL, quizID), teacher.Token, nil)

	res.Extra = fmt.Sprintf("ws_acks=%d ws_errors=%d (%.1f acks/sec)",
		ackCount.Load(), wsErrs.Load(), float64(ackCount.Load())/duration.Seconds())
	return res, nil
}

func runMultiRoomWS(client *http.Client, baseURL string, teacher userCred, students []userCred, numRooms, perRoom, answersPerStudent int) (benchResult, error) {
	if len(students) < numRooms*perRoom {
		return benchResult{}, fmt.Errorf("need %d students, have %d", numRooms*perRoom, len(students))
	}

	type roomSetup struct {
		quizID uint
		code   string
		slice  []userCred
		tWS    *websocket.Conn
	}
	rooms := make([]roomSetup, numRooms)

	for r := 0; r < numRooms; r++ {
		qID, code, err := createSampleQuiz(client, baseURL, teacher.Token, fmt.Sprintf("MultiRoom_%d_%d", r, time.Now().UnixNano()))
		if err != nil {
			return benchResult{}, err
		}
		slice := students[r*perRoom : (r+1)*perRoom]
		if _, jErr := runJoinStorm(client, baseURL, code, slice); jErr != nil {
			return benchResult{}, fmt.Errorf("join room %d failed: %w", r, jErr)
		}
		tWS, dErr := dialWSConn(wsEndpoint(baseURL, code, teacher.Token))
		if dErr != nil {
			return benchResult{}, fmt.Errorf("teacher dial room %d failed: %w", r, dErr)
		}
		go func(tw *websocket.Conn) {
			for {
				if _, _, rErr := tw.ReadMessage(); rErr != nil {
					return
				}
			}
		}(tWS)
		rooms[r] = roomSetup{quizID: qID, code: code, slice: slice, tWS: tWS}
	}
	defer func() {
		for _, r := range rooms {
			if r.tWS != nil {
				_ = r.tWS.Close()
			}
		}
	}()

	type studentSession struct {
		conn    *websocket.Conn
		sentCh  chan time.Time
		started chan struct{}
		lats    []int64
		errs    int64
		done    chan struct{}
	}

	totalConns := numRooms * perRoom
	sessions := make([]*studentSession, totalConns)
	var dialErrs atomic.Int64
	var dialWG sync.WaitGroup
	sem := make(chan struct{}, 64)

	for r := 0; r < numRooms; r++ {
		rm := rooms[r]
		for sIdx, cred := range rm.slice {
			globalIdx := r*perRoom + sIdx
			dialWG.Add(1)
			go func(gIdx int, code string, tok string) {
				defer dialWG.Done()
				sem <- struct{}{}
				conn, dErr := dialWSConn(wsEndpoint(baseURL, code, tok))
				<-sem
				if dErr != nil {
					dialErrs.Add(1)
					return
				}
				sess := &studentSession{
					conn:    conn,
					sentCh:  make(chan time.Time, answersPerStudent+32),
					started: make(chan struct{}),
					lats:    make([]int64, 0, answersPerStudent),
					done:    make(chan struct{}),
				}
				sessions[gIdx] = sess

				go func() {
					defer close(sess.done)
					var startOnce sync.Once
					acks := 0
					for {
						_, msgBytes, rErr := conn.ReadMessage()
						if rErr != nil {
							return
						}
						var frame struct {
							Type string `json:"type"`
						}
						if json.Unmarshal(msgBytes, &frame) != nil {
							continue
						}
						switch frame.Type {
						case "start_quiz_event":
							startOnce.Do(func() { close(sess.started) })
						case "answer_ack":
							select {
							case t0 := <-sess.sentCh:
								sess.lats = append(sess.lats, time.Since(t0).Microseconds())
							default:
							}
							acks++
							if acks >= answersPerStudent {
								return
							}
						}
					}
				}()
			}(globalIdx, rm.code, cred.Token)
		}
	}
	dialWG.Wait()
	if dialErrs.Load() > 0 {
		for _, s := range sessions {
			if s != nil {
				_ = s.conn.Close()
			}
		}
		return benchResult{}, fmt.Errorf("%d WS connections failed during multi-room dial", dialErrs.Load())
	}

	// Start all rooms in parallel
	var startWG sync.WaitGroup
	var startErr atomic.Bool
	for r := 0; r < numRooms; r++ {
		startWG.Add(1)
		go func(qID uint) {
			defer startWG.Done()
			st, _, _, err := doJSONReq(client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", baseURL, qID), teacher.Token, nil)
			if err != nil || st != http.StatusOK {
				startErr.Store(true)
			}
		}(rooms[r].quizID)
	}
	startWG.Wait()
	if startErr.Load() {
		return benchResult{}, fmt.Errorf("failed starting one or more rooms")
	}

	for _, s := range sessions {
		select {
		case <-s.started:
		case <-time.After(15 * time.Second):
			return benchResult{}, fmt.Errorf("timed out waiting for start_quiz_event in multi-room")
		}
	}

	startWall := time.Now()
	var sendWG sync.WaitGroup
	for _, s := range sessions {
		sendWG.Add(1)
		go func(sess *studentSession) {
			defer sendWG.Done()
			for a := 0; a < answersPerStudent; a++ {
				frame := map[string]any{
					"type":    "answer",
					"payload": sampleAnswerPayload(a),
				}
				sess.sentCh <- time.Now()
				if wErr := sess.conn.WriteJSON(frame); wErr != nil {
					sess.errs++
					return
				}
			}
		}(s)
	}
	sendWG.Wait()

	deadline := time.After(60 * time.Second)
	for _, s := range sessions {
		select {
		case <-s.done:
		case <-deadline:
			_ = s.conn.Close()
			return benchResult{}, fmt.Errorf("timed out waiting for multi-room answer_ack replies")
		}
	}
	elapsed := time.Since(startWall)

	for _, s := range sessions {
		_ = s.conn.Close()
	}

	for _, rm := range rooms {
		st, _, raw, err := doJSONReq(client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", baseURL, rm.quizID), teacher.Token, nil)
		if err != nil || st != http.StatusOK {
			return benchResult{}, fmt.Errorf("end quiz %d failed (%d, %v): %s", rm.quizID, st, err, string(raw))
		}
	}

	allLats := make([]int64, 0, totalConns*answersPerStudent)
	var totalErrs int64
	for _, s := range sessions {
		allLats = append(allLats, s.lats...)
		totalErrs += s.errs
	}
	extra := fmt.Sprintf("simultaneous_rooms=%d concurrent_student_ws=%d concurrent_total_ws=%d", numRooms, totalConns, totalConns+numRooms)
	return summarizeLatenciesUs(
		fmt.Sprintf("Multi-Room WS (%d rooms x %d students x %d answers)", numRooms, perRoom, answersPerStudent),
		allLats, totalErrs, elapsed, nil, extra,
	), nil
}

func main() {
	target := flag.String("target", "http://127.0.0.1:18080", "Target backend base URL")
	mode := flag.String("mode", "all", "Scenario mode: all, health, profile, quiz-detail, join, ws-answers, mixed, multi-room, results-storm")
	concurrency := flag.Int("concurrency", 128, "Concurrent HTTP worker goroutines")
	duration := flag.Duration("duration", 5*time.Second, "Duration per HTTP/mixed scenario")
	wsStudents := flag.Int("ws-students", 200, "Concurrent student WebSockets per room")
	wsAnswers := flag.Int("ws-answers", 50, "Answers sent per student in WS modes")
	roomsFlag := flag.Int("rooms", 1, "Simultaneous rooms in multi-room mode")
	adminKey := flag.String("admin-key", "bench-admin-key", "Admin registration key (unused unless needed)")
	flag.Parse()

	_ = adminKey
	baseURL := strings.TrimRight(*target, "/")

	poolSize := *concurrency * 2
	if *wsStudents**roomsFlag*2 > poolSize {
		poolSize = *wsStudents * *roomsFlag * 2
	}
	if poolSize < 512 {
		poolSize = 512
	}

	transport := &http.Transport{
		MaxIdleConns:        poolSize,
		MaxIdleConnsPerHost: poolSize,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
	}

	// Verify server health before bootstrapping
	st, _, raw, err := doJSONReq(client, http.MethodGet, baseURL+"/health", "", nil)
	if err != nil || st != http.StatusOK {
		log.Fatalf("Target %s unhealthy (%d, %v): %s", baseURL, st, err, string(raw))
	}

	ts := time.Now().UnixNano()
	fmt.Printf("================================================================\n")
	fmt.Printf("Quizzer Load Test | target=%s | mode=%s | http_conc=%d | dur=%s | rooms=%d | ws_students=%d | ws_answers=%d\n",
		baseURL, *mode, *concurrency, *duration, *roomsFlag, *wsStudents, *wsAnswers)
	fmt.Printf("================================================================\n")

	runScenario := func(name string) bool {
		return *mode == "all" || *mode == name
	}

	var results []benchResult

	if runScenario("health") {
		healthURL := baseURL + "/health"
		r := runHTTPBenchmark("GET /health", client, *concurrency, *duration, func(_, _ int) (*http.Request, error) {
			return http.NewRequest(http.MethodGet, healthURL, nil)
		})
		r.printSummary()
		results = append(results, r)
		if *mode == "health" {
			return
		}
	}

	// Bootstrap teacher + students
	bootStart := time.Now()
	teacher, err := registerUser(client, baseURL, fmt.Sprintf("lt_teacher_%d@example.com", ts), "pass1234", "teacher", "Load Teacher", "")
	if err != nil {
		log.Fatalf("Failed creating teacher: %v", err)
	}
	studentCount := *wsStudents
	if *mode == "multi-room" && *roomsFlag > 1 {
		studentCount = *roomsFlag * *wsStudents
	}
	if studentCount < 32 {
		studentCount = 32
	}
	students, err := registerStudentPool(client, baseURL, fmt.Sprintf("lt_stud_%d", ts), studentCount)
	if err != nil {
		log.Fatalf("Failed creating students: %v", err)
	}
	fmt.Printf("[bootstrap] Registered 1 teacher + %d students in %s\n", len(students), time.Since(bootStart).Round(time.Millisecond))

	httpTokPool := students
	if len(httpTokPool) > 32 {
		httpTokPool = httpTokPool[:32]
	}

	if runScenario("profile") {
		profileURL := baseURL + "/user/profile"
		r := runHTTPBenchmark("GET /user/profile (auth)", client, *concurrency, *duration, func(workerID, iter int) (*http.Request, error) {
			req, reqErr := http.NewRequest(http.MethodGet, profileURL, nil)
			if reqErr != nil {
				return nil, reqErr
			}
			req.Header.Set("Authorization", "Bearer "+httpTokPool[(workerID+iter)%len(httpTokPool)].Token)
			return req, nil
		})
		r.printSummary()
		results = append(results, r)
	}

	if runScenario("quiz-detail") || runScenario("join") || runScenario("ws-answers") {
		quizID, code, qErr := createSampleQuiz(client, baseURL, teacher.Token, fmt.Sprintf("LoadQuiz_%d", ts))
		if qErr != nil {
			log.Fatalf("Failed creating quiz: %v", qErr)
		}

		if runScenario("join") || runScenario("ws-answers") {
			jr, jErr := runJoinStorm(client, baseURL, code, students[:*wsStudents])
			if jErr != nil {
				log.Fatalf("Join storm failed: %v", jErr)
			}
			if runScenario("join") {
				jr.printSummary()
				results = append(results, jr)
			}
		}

		if runScenario("quiz-detail") {
			detailURL := fmt.Sprintf("%s/quiz/%d", baseURL, quizID)
			r := runHTTPBenchmark(fmt.Sprintf("GET /quiz/%d (auth student)", quizID), client, *concurrency, *duration, func(workerID, iter int) (*http.Request, error) {
				req, reqErr := http.NewRequest(http.MethodGet, detailURL, nil)
				if reqErr != nil {
					return nil, reqErr
				}
				req.Header.Set("Authorization", "Bearer "+httpTokPool[(workerID+iter)%len(httpTokPool)].Token)
				return req, nil
			})
			r.printSummary()
			results = append(results, r)
		}

		if runScenario("ws-answers") {
			wsRes, wsErr := runWSStorm(client, baseURL, code, quizID, teacher, students[:*wsStudents], *wsAnswers)
			if wsErr != nil {
				log.Fatalf("WS storm failed: %v", wsErr)
			}
			wsRes.printSummary()
			results = append(results, wsRes)
		}
	}

	if runScenario("mixed") {
		quizID, code, qErr := createSampleQuiz(client, baseURL, teacher.Token, fmt.Sprintf("MixedQuiz_%d", ts))
		if qErr != nil {
			log.Fatalf("Failed creating mixed quiz: %v", qErr)
		}
		if _, jErr := runJoinStorm(client, baseURL, code, students[:*wsStudents]); jErr != nil {
			log.Fatalf("Mixed join failed: %v", jErr)
		}
		mr, mErr := runMixedLoad(client, baseURL, code, quizID, teacher, students[:*wsStudents], *concurrency, *duration)
		if mErr != nil {
			log.Fatalf("Mixed scenario failed: %v", mErr)
		}
		mr.printSummary()
		results = append(results, mr)
	}

	if *mode == "multi-room" {
		mrr, err := runMultiRoomWS(client, baseURL, teacher, students, *roomsFlag, *wsStudents, *wsAnswers)
		if err != nil {
			log.Fatalf("Multi-room WS benchmark failed: %v", err)
		}
		mrr.printSummary()
		results = append(results, mrr)
	}

	if *mode == "results-storm" {
		quizID, code, qErr := createSampleQuiz(client, baseURL, teacher.Token, fmt.Sprintf("ResultsStorm_%d", ts))
		if qErr != nil {
			log.Fatalf("Failed creating results-storm quiz: %v", qErr)
		}
		if _, jErr := runJoinStorm(client, baseURL, code, students[:*wsStudents]); jErr != nil {
			log.Fatalf("Results-storm join failed: %v", jErr)
		}
		wsRes, wsErr := runWSStorm(client, baseURL, code, quizID, teacher, students[:*wsStudents], 5)
		if wsErr != nil {
			log.Fatalf("Results-storm WS warmup failed: %v", wsErr)
		}
		_ = wsRes
		resultsURL := fmt.Sprintf("%s/quiz/%d/results", baseURL, quizID)
		rs := runHTTPBenchmark(
			fmt.Sprintf("GET /quiz/%d/results (%d participants thundering herd)", quizID, *wsStudents),
			client, *concurrency, *duration,
			func(workerID, iter int) (*http.Request, error) {
				req, reqErr := http.NewRequest(http.MethodGet, resultsURL, nil)
				if reqErr != nil {
					return nil, reqErr
				}
				req.Header.Set("Authorization", "Bearer "+httpTokPool[(workerID+iter)%len(httpTokPool)].Token)
				return req, nil
			},
		)
		rs.printSummary()
		results = append(results, rs)
	}

	// Exit non-zero if any unexpected HTTP/WS errors occurred
	for _, r := range results {
		if r.Errors > 0 {
			fmt.Fprintf(os.Stderr, "\nFAILED: scenario %q reported %d errors\n", r.Name, r.Errors)
			os.Exit(1)
		}
	}
	fmt.Printf("\nALL SCENARIOS COMPLETED WITH 0 ERRORS.\n")
}
