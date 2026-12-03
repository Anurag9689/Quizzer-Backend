package main

import (
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"

	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"
)

func TestScale10kSimultaneousRooms(t *testing.T) {
	socManager.GetManager().Reset()
	sockets.GetSessionStore().ClearAll()
	t.Cleanup(func() {
		socManager.GetManager().Reset()
		sockets.GetSessionStore().ClearAll()
	})

	runtime.GC()
	var mBefore runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	const totalRooms = 10000
	mgr := socManager.GetManager()
	store := sockets.GetSessionStore()

	startCreate := time.Now()
	var roomIdx atomic.Int64
	var wg sync.WaitGroup
	const createWorkers = 16
	for w := 0; w < createWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(roomIdx.Add(1) - 1)
				if i >= totalRooms {
					return
				}
				code := fmt.Sprintf("mega-room-%05d", i)
				room := mgr.CreateRoom(uint(i+1), code, uint(100000+i))
				room.StartQuiz.Store(true)
				for s := 1; s <= 5; s++ {
					room.AddParticipant(uint(i*10 + s))
				}
			}
		}()
	}
	wg.Wait()
	createDur := time.Since(startCreate)

	const totalWrites = 200000
	const writeWorkers = 64
	startWrites := time.Now()
	var writeSeq atomic.Int64
	for w := 0; w < writeWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				seq := int(writeSeq.Add(1) - 1)
				if seq >= totalWrites {
					return
				}
				rID := uint((seq % totalRooms) + 1)
				uID := uint((int(rID)-1)*10 + (seq%5 + 1))
				qID := (seq % 4) + 1
				store.RecordAnswerAndList(rID, uID, utils.QuizAnswer{
					QuestionID: qID,
					Answer:     []string{"Paris"},
					Timestamp:  time.Now().UnixMilli(),
				})
			}
		}()
	}
	wg.Wait()
	writeDur := time.Since(startWrites)

	if _, ok := mgr.GetRoom("mega-room-00000"); !ok {
		t.Fatalf("expected room 0 to exist")
	}
	if _, ok := mgr.GetRoom("mega-room-09999"); !ok {
		t.Fatalf("expected room 9999 to exist")
	}
	snaps := mgr.GetAllRoomsSnapshot()
	if len(snaps) != totalRooms {
		t.Fatalf("expected %d room snapshots, got %d", totalRooms, len(snaps))
	}

	runtime.GC()
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)
	var heapDeltaMB float64
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		heapDeltaMB = float64(mAfter.HeapAlloc-mBefore.HeapAlloc) / (1024 * 1024)
	}

	t.Logf("10k simultaneous rooms created in %s | 200k sharded answer writes in %s (%.0f writes/s) | live HeapAlloc delta=%.2f MB",
		createDur.Round(time.Millisecond), writeDur.Round(time.Millisecond),
		float64(totalWrites)/writeDur.Seconds(), heapDeltaMB)
}

func TestScaleMegaRoom10kParticipantsFinalizeAndResults(t *testing.T) {
	srv := setupTestServer(t)
	client := srv.Client()
	wsBase := "ws" + stringTrimHTTPPrefix(srv.URL)

	teacherTok, _ := registerAndLogin(t, client, srv.URL, "mega_teach@example.com", "pass1234", "teacher", "Mega Host", "")

	questions := make([]any, 0, 10)
	for q := 1; q <= 10; q++ {
		switch q % 5 {
		case 1:
			questions = append(questions, map[string]any{
				"id": q, "text": fmt.Sprintf("MCQ %d", q), "type": "mcq", "points": 2,
				"options": []any{
					map[string]any{"option": "A", "correct": true},
					map[string]any{"option": "B", "correct": false},
				},
			})
		case 2:
			questions = append(questions, map[string]any{
				"id": q, "text": fmt.Sprintf("MSQ %d", q), "type": "msq", "points": 2,
				"options": []any{
					map[string]any{"option": "X", "correct": true},
					map[string]any{"option": "Y", "correct": true},
					map[string]any{"option": "Z", "correct": false},
				},
			})
		case 3:
			questions = append(questions, map[string]any{
				"id": q, "text": fmt.Sprintf("Num %d", q), "type": "numeric", "points": 2,
				"correct_answer": 42,
			})
		case 4:
			questions = append(questions, map[string]any{
				"id": q, "text": fmt.Sprintf("Short %d", q), "type": "short_answer", "points": 2,
				"accepted_answers": []any{"go", "golang"},
			})
		default:
			questions = append(questions, map[string]any{
				"id": q, "text": fmt.Sprintf("TF %d", q), "type": "true_false", "points": 2,
				"options": []any{
					map[string]any{"option": "True", "correct": true},
					map[string]any{"option": "False", "correct": false},
				},
			})
		}
	}

	st, createBody, raw := doJSON(t, client, http.MethodPost, srv.URL+"/quiz", teacherTok, map[string]any{
		"quiz_event_name": "10k Mega Room",
		"quiz_json": map[string]any{
			"duration": 300,
			"settings": map[string]any{
				"allow_student_review": true,
				"show_correct_answers": true,
				"show_leaderboard":     true,
			},
			"questions": questions,
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create mega quiz failed (%d): %s", st, string(raw))
	}
	code := createBody["channel_code"].(string)
	quizID := uint(createBody["quiz_event"].(map[string]any)["ID"].(float64))

	// Batch-insert 10,000 student accounts without bcrypt cost
	const totalParticipants = 10000
	users := make([]models.User, totalParticipants)
	for i := 0; i < totalParticipants; i++ {
		users[i] = models.User{
			Email:    fmt.Sprintf("megas%05d@example.com", i),
			Password: "$2a$10$benchplaceholderhash000000000000000000000000000000000",
			UserType: "student",
			UserDetails: models.UserDetails{
				FullName: fmt.Sprintf("Mega Student %d", i),
			},
		}
	}
	seedStart := time.Now()
	if err := db.DB.Transaction(func(tx *gorm.DB) error {
		return tx.Omit("QuizEvents", "EventResults").CreateInBatches(&users, 500).Error
	}); err != nil {
		t.Fatalf("batch insert 10k students failed: %v", err)
	}
	t.Logf("Seeded 10,000 students in %s", time.Since(seedStart).Round(time.Millisecond))

	signToken := func(u models.User) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"id":   u.ID,
			"role": u.UserType,
			"exp":  time.Now().Add(24 * time.Hour).Unix(),
		})
		signed, sErr := tok.SignedString(utils.GetSecretKeyBytes())
		if sErr != nil {
			t.Fatalf("sign token failed: %v", sErr)
		}
		return signed
	}

	sampleTokens := make([]string, 64)
	for i := 0; i < len(sampleTokens); i++ {
		sampleTokens[i] = signToken(users[i])
	}

	// Join student 0 via HTTP & attach WS to inspect bounded end_quiz_event payload
	st, _, raw = doJSON(t, client, http.MethodPost, srv.URL+"/quiz/join", sampleTokens[0], map[string]any{
		"channel_code": code,
	})
	if st != http.StatusOK {
		t.Fatalf("student 0 join failed (%d): %s", st, string(raw))
	}
	sWS := dialTestWS(t, wsBase, code, sampleTokens[0])
	defer sWS.Close()
	readMsgOfType(t, sWS, sockets.MsgTypeRoomJoined)

	room, ok := socManager.GetManager().GetRoom(code)
	if !ok || room == nil {
		t.Fatalf("room %s not found", code)
	}
	for i := 1; i < totalParticipants; i++ {
		room.AddParticipant(users[i].ID)
	}

	st, _, raw = doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/start", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("start mega quiz failed (%d): %s", st, string(raw))
	}
	readMsgOfType(t, sWS, sockets.MsgTypeQuizStarted)

	// Record 10 answers x 10,000 participants = 100,000 answers into SessionStore in parallel
	store := sockets.GetSessionStore()
	nowMs := time.Now().UnixMilli()
	var idx atomic.Int64
	var wg sync.WaitGroup
	workers := runtime.GOMAXPROCS(0)
	ansStart := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(idx.Add(1) - 1)
				if i >= totalParticipants {
					return
				}
				uid := users[i].ID
				for q := 1; q <= 10; q++ {
					var ans any
					switch q % 5 {
					case 1:
						ans = []string{"A"}
					case 2:
						if i%2 == 0 {
							ans = []string{"X", "Y"}
						} else {
							ans = []string{"X"}
						}
					case 3:
						ans = 42
					case 4:
						ans = "golang"
					default:
						ans = []string{"True"}
					}
					store.RecordAnswer(quizID, uid, utils.QuizAnswer{
						QuestionID: q,
						Answer:     ans,
						Timestamp:  nowMs + int64(q*100),
					})
				}
			}
		}()
	}
	wg.Wait()
	t.Logf("Recorded 100,000 answers across 10k participants in %s", time.Since(ansStart).Round(time.Millisecond))

	// Finalize 10,000-participant quiz
	endStart := time.Now()
	st, endBody, raw := doJSON(t, client, http.MethodPost, fmt.Sprintf("%s/quiz/%d/end", srv.URL, quizID), teacherTok, nil)
	endDur := time.Since(endStart)
	if st != http.StatusOK {
		t.Fatalf("end mega quiz failed (%d): %s", st, string(raw))
	}
	t.Logf("Finalized 10,000 participants (parallel grading + batched upsert + compact leaderboard) in %s", endDur.Round(time.Millisecond))

	if endLB, _ := endBody["leaderboard"].([]any); len(endLB) > 200 {
		t.Fatalf("expected compact end leaderboard <= 200, got %d", len(endLB))
	}

	// Verify bounded WS end_quiz_event broadcast
	endMsg := readMsgOfType(t, sWS, sockets.MsgTypeEndQuiz)
	payload, _ := endMsg["payload"].(map[string]any)
	if int(payload["total_participants"].(float64)) != totalParticipants {
		t.Fatalf("expected end_quiz_event total_participants=%d, got %+v", totalParticipants, payload["total_participants"])
	}
	wsLB, _ := payload["leaderboard"].([]any)
	if len(wsLB) != 50 {
		t.Fatalf("expected bounded WS top-50 leaderboard, got %d", len(wsLB))
	}
	if _, hasExtra := wsLB[0].(map[string]any)["extra_json_info"]; hasExtra {
		t.Fatalf("expected extra_json_info stripped from WS broadcast, got %+v", wsLB[0])
	}

	var dbCount int64
	db.DB.Model(&models.EventResult{}).Where("quiz_event_id = ?", quizID).Count(&dbCount)
	if dbCount != totalParticipants {
		t.Fatalf("expected %d persisted EventResult rows, got %d", totalParticipants, dbCount)
	}

	// Verify pagination & concurrent thundering herd on GET /quiz/{id}/results
	st, pageBody, raw := doJSON(t, client, http.MethodGet, fmt.Sprintf("%s/quiz/%d/results?limit=50&offset=5000", srv.URL, quizID), teacherTok, nil)
	if st != http.StatusOK {
		t.Fatalf("paginated results failed (%d): %s", st, string(raw))
	}
	if int(pageBody["total_participants"].(float64)) != totalParticipants {
		t.Fatalf("expected total_participants=%d, got %+v", totalParticipants, pageBody["total_participants"])
	}
	pageLB, _ := pageBody["leaderboard"].([]any)
	if len(pageLB) != 50 || int(pageLB[0].(map[string]any)["rank"].(float64)) != 5001 {
		t.Fatalf("unexpected paginated slice: len=%d first=%+v", len(pageLB), pageLB[0])
	}

	// Concurrent 64-worker student results storm (1,280 requests)
	stormStart := time.Now()
	const stormWorkers = 64
	const reqsPerWorker = 20
	var errCount atomic.Int64
	resultsURL := fmt.Sprintf("%s/quiz/%d/results", srv.URL, quizID)
	for w := 0; w < stormWorkers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			tok := sampleTokens[wid%len(sampleTokens)]
			for rIdx := 0; rIdx < reqsPerWorker; rIdx++ {
				req, _ := http.NewRequest(http.MethodGet, resultsURL, nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				resp, rErr := client.Do(req)
				if rErr != nil {
					errCount.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					errCount.Add(1)
				}
			}
		}(w)
	}
	wg.Wait()
	stormDur := time.Since(stormStart)
	if errCount.Load() > 0 {
		t.Fatalf("results storm reported %d non-200 responses", errCount.Load())
	}
	t.Logf("10k-participant GET /quiz/%d/results storm: %d reqs in %s (%.1f req/s, 0 errors)",
		quizID, stormWorkers*reqsPerWorker, stormDur.Round(time.Millisecond),
		float64(stormWorkers*reqsPerWorker)/stormDur.Seconds())
}

func stringTrimHTTPPrefix(u string) string {
	if len(u) >= 4 && u[:4] == "http" {
		return u[4:]
	}
	return u
}
