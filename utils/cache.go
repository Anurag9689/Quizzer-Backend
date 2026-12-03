package utils

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
)

const (
	numCacheShards    = 64
	defaultCacheTTL   = 30 * time.Second
	maxTokensPerShard = 4096
)

var (
	secretKeyValue     atomic.Value
	verboseLogsFlag    atomic.Bool
	roomPersistEnabled atomic.Bool

	userShards     [numCacheShards]userCacheShard
	tokenShards    [numCacheShards]tokenCacheShard
	quizIDShards   [numCacheShards]quizIDCacheShard
	quizCodeShards [numCacheShards]quizCodeCacheShard
	resultsShards  [numCacheShards]resultsCacheShard
)

type cachedUserEntry struct {
	user      models.User
	expiresAt int64
}

type userCacheShard struct {
	mu     sync.RWMutex
	users  map[uint]cachedUserEntry
	epochs map[uint]uint64
}

type cachedTokenEntry struct {
	userID    uint
	epoch     uint64
	expiresAt int64
}

type tokenCacheShard struct {
	mu     sync.RWMutex
	tokens map[string]cachedTokenEntry
}

type CachedQuizData struct {
	QuizEvent            models.QuizEvent
	Settings             QuizSettings
	RawQuizJSON          json.RawMessage
	SanitizedStudentJSON json.RawMessage
	QuizStatus           string
	HasPasscode          bool
	expiresAt            int64
}

type quizIDCacheShard struct {
	mu    sync.RWMutex
	items map[uint]CachedQuizData
}

type quizCodeCacheShard struct {
	mu    sync.RWMutex
	items map[string]CachedQuizData
}

type CachedQuizResults struct {
	QuizEvent           models.QuizEvent
	Settings            QuizSettings
	TotalParticipants   int
	AverageScore        float64
	HighestScore        int
	TotalPossiblePoints int
	QuestionStats       json.RawMessage
	QuestionMeta        map[int]map[string]any
	SummaryLeaderboard  []LeaderboardEntry
	RankIdxByUser       map[uint]int
	RawExtraByUser      map[uint][]byte
	expiresAt           int64
}

type resultsCacheShard struct {
	mu    sync.RWMutex
	items map[uint]CachedQuizResults
}

func init() {
	initCacheMaps()
	RefreshEnvCache()
	db.RegisterInitHook(ResetCaches)
}

func initCacheMaps() {
	for i := 0; i < numCacheShards; i++ {
		userShards[i].users = make(map[uint]cachedUserEntry)
		userShards[i].epochs = make(map[uint]uint64)
		tokenShards[i].tokens = make(map[string]cachedTokenEntry)
		quizIDShards[i].items = make(map[uint]CachedQuizData)
		quizCodeShards[i].items = make(map[string]CachedQuizData)
		resultsShards[i].items = make(map[uint]CachedQuizResults)
	}
}

func RefreshEnvCache() {
	secret := os.Getenv("SECRET_KEY")
	secretKeyValue.Store([]byte(secret))
	verbose := strings.EqualFold(strings.TrimSpace(os.Getenv("VERBOSE_LOGS")), "true")
	verboseLogsFlag.Store(verbose)
	socManager.SetVerboseLogging(verbose)
	persist := !strings.EqualFold(strings.TrimSpace(os.Getenv("ROOM_PERSIST_ENABLED")), "false")
	roomPersistEnabled.Store(persist)
}

func RoomPersistEnabled() bool {
	return roomPersistEnabled.Load()
}

func GetSecretKeyBytes() []byte {
	if v := secretKeyValue.Load(); v != nil {
		if b, ok := v.([]byte); ok && len(b) > 0 {
			return b
		}
	}
	secret := os.Getenv("SECRET_KEY")
	if secret != "" {
		b := []byte(secret)
		secretKeyValue.Store(b)
		return b
	}
	return nil
}

func VerboseLogsEnabled() bool {
	return verboseLogsFlag.Load()
}

func ResetCaches() {
	for i := 0; i < numCacheShards; i++ {
		userShards[i].mu.Lock()
		userShards[i].users = make(map[uint]cachedUserEntry)
		userShards[i].epochs = make(map[uint]uint64)
		userShards[i].mu.Unlock()

		tokenShards[i].mu.Lock()
		tokenShards[i].tokens = make(map[string]cachedTokenEntry)
		tokenShards[i].mu.Unlock()

		quizIDShards[i].mu.Lock()
		quizIDShards[i].items = make(map[uint]CachedQuizData)
		quizIDShards[i].mu.Unlock()

		quizCodeShards[i].mu.Lock()
		quizCodeShards[i].items = make(map[string]CachedQuizData)
		quizCodeShards[i].mu.Unlock()

		resultsShards[i].mu.Lock()
		resultsShards[i].items = make(map[uint]CachedQuizResults)
		resultsShards[i].mu.Unlock()
	}
	models.ClearQuizFileCache()
	RefreshEnvCache()
}

func fnv64a(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func InvalidateUserCache(userID uint) {
	if userID == 0 {
		return
	}
	s := &userShards[userID&(numCacheShards-1)]
	s.mu.Lock()
	delete(s.users, userID)
	s.epochs[userID]++
	s.mu.Unlock()
}

func lookupCachedTokenAndUser(tokenStr string) (*models.User, bool) {
	ts := &tokenShards[fnv64a(tokenStr)&(numCacheShards-1)]
	now := time.Now().UnixNano()

	ts.mu.RLock()
	tEntry, ok := ts.tokens[tokenStr]
	ts.mu.RUnlock()
	if !ok || now >= tEntry.expiresAt {
		return nil, false
	}

	us := &userShards[tEntry.userID&(numCacheShards-1)]
	us.mu.RLock()
	curEpoch := us.epochs[tEntry.userID]
	uEntry, uOK := us.users[tEntry.userID]
	us.mu.RUnlock()
	if !uOK || curEpoch != tEntry.epoch || now >= uEntry.expiresAt {
		return nil, false
	}

	uCopy := uEntry.user
	return &uCopy, true
}

func storeCachedTokenAndUser(tokenStr string, user models.User, jwtExpNs int64) {
	now := time.Now().UnixNano()
	deadline := now + int64(defaultCacheTTL)
	if jwtExpNs > 0 && jwtExpNs < deadline {
		deadline = jwtExpNs
	}
	if deadline <= now {
		return
	}

	us := &userShards[user.ID&(numCacheShards-1)]
	us.mu.Lock()
	epoch := us.epochs[user.ID]
	us.users[user.ID] = cachedUserEntry{
		user:      user,
		expiresAt: deadline,
	}
	us.mu.Unlock()

	ts := &tokenShards[fnv64a(tokenStr)&(numCacheShards-1)]
	ts.mu.Lock()
	if len(ts.tokens) >= maxTokensPerShard {
		for k, v := range ts.tokens {
			if now >= v.expiresAt {
				delete(ts.tokens, k)
			}
		}
		if len(ts.tokens) >= maxTokensPerShard {
			removed := 0
			for k := range ts.tokens {
				delete(ts.tokens, k)
				removed++
				if removed >= 64 {
					break
				}
			}
		}
	}
	ts.tokens[tokenStr] = cachedTokenEntry{
		userID:    user.ID,
		epoch:     epoch,
		expiresAt: deadline,
	}
	ts.mu.Unlock()
}

func buildCachedQuizData(quizEvent models.QuizEvent) (CachedQuizData, error) {
	quizJson, err := quizEvent.GetQuizJsonFileMap()
	if err != nil {
		return CachedQuizData{}, err
	}

	settings := ExtractQuizSettings(quizJson)
	quizStatus := quizEvent.Status
	if s, ok := quizJson["status"].(string); ok && strings.TrimSpace(s) != "" {
		quizStatus = strings.TrimSpace(s)
	}

	rawBytes, err := json.Marshal(quizJson)
	if err != nil {
		return CachedQuizData{}, err
	}

	sanitizedMap := SanitizeQuizForStudent(quizJson)
	sanitizedBytes, err := json.Marshal(sanitizedMap)
	if err != nil {
		return CachedQuizData{}, err
	}

	return CachedQuizData{
		QuizEvent:            quizEvent,
		Settings:             settings,
		RawQuizJSON:          json.RawMessage(rawBytes),
		SanitizedStudentJSON: json.RawMessage(sanitizedBytes),
		QuizStatus:           quizStatus,
		HasPasscode:          strings.TrimSpace(quizEvent.AccessPasscode) != "",
		expiresAt:            time.Now().Add(defaultCacheTTL).UnixNano(),
	}, nil
}

func storeQuizCacheEntry(entry CachedQuizData) {
	idShard := &quizIDShards[entry.QuizEvent.ID&(numCacheShards-1)]
	idShard.mu.Lock()
	idShard.items[entry.QuizEvent.ID] = entry
	idShard.mu.Unlock()

	if entry.QuizEvent.ChannelCode != nil {
		code := strings.TrimSpace(*entry.QuizEvent.ChannelCode)
		if code != "" {
			codeShard := &quizCodeShards[fnv64a(code)&(numCacheShards-1)]
			codeShard.mu.Lock()
			codeShard.items[code] = entry
			codeShard.mu.Unlock()
		}
	}
}

func GetCachedQuizByID(quizID uint) (*CachedQuizData, int, error) {
	now := time.Now().UnixNano()
	idShard := &quizIDShards[quizID&(numCacheShards-1)]
	idShard.mu.RLock()
	entry, ok := idShard.items[quizID]
	idShard.mu.RUnlock()
	if ok && now < entry.expiresAt {
		return &entry, http.StatusOK, nil
	}

	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, quizID).Error; err != nil {
		return nil, http.StatusNotFound, err
	}

	built, err := buildCachedQuizData(quizEvent)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	storeQuizCacheEntry(built)
	return &built, http.StatusOK, nil
}

func GetCachedQuizByChannel(channelCode string) (*CachedQuizData, int, error) {
	code := strings.TrimSpace(channelCode)
	now := time.Now().UnixNano()
	codeShard := &quizCodeShards[fnv64a(code)&(numCacheShards-1)]
	codeShard.mu.RLock()
	entry, ok := codeShard.items[code]
	codeShard.mu.RUnlock()
	if ok && now < entry.expiresAt {
		return &entry, http.StatusOK, nil
	}

	var quizEvent models.QuizEvent
	if err := db.DB.Where("channel_code = ?", code).First(&quizEvent).Error; err != nil {
		return nil, http.StatusNotFound, err
	}

	built, err := buildCachedQuizData(quizEvent)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	storeQuizCacheEntry(built)
	return &built, http.StatusOK, nil
}

func InvalidateQuizCache(quizID uint, channelCode string) {
	code := strings.TrimSpace(channelCode)
	if quizID > 0 {
		idShard := &quizIDShards[quizID&(numCacheShards-1)]
		idShard.mu.Lock()
		if code == "" {
			if existing, ok := idShard.items[quizID]; ok && existing.QuizEvent.ChannelCode != nil {
				code = strings.TrimSpace(*existing.QuizEvent.ChannelCode)
			}
		}
		delete(idShard.items, quizID)
		idShard.mu.Unlock()
	}
	if code != "" {
		codeShard := &quizCodeShards[fnv64a(code)&(numCacheShards-1)]
		codeShard.mu.Lock()
		delete(codeShard.items, code)
		codeShard.mu.Unlock()
	}
}

func InvalidateResultsCache(quizEventID uint) {
	if quizEventID == 0 {
		return
	}
	rs := &resultsShards[quizEventID&(numCacheShards-1)]
	rs.mu.Lock()
	delete(rs.items, quizEventID)
	rs.mu.Unlock()
}

func GetCachedQuizResults(quizEventID uint) (*CachedQuizResults, int, error) {
	now := time.Now().UnixNano()
	rs := &resultsShards[quizEventID&(numCacheShards-1)]
	rs.mu.RLock()
	entry, ok := rs.items[quizEventID]
	rs.mu.RUnlock()
	if ok && now < entry.expiresAt {
		return &entry, http.StatusOK, nil
	}

	built, status, err := buildCachedQuizResults(quizEventID)
	if err != nil {
		return nil, status, err
	}

	rs.mu.Lock()
	rs.items[quizEventID] = built
	rs.mu.Unlock()
	return &built, http.StatusOK, nil
}

func buildCachedQuizResults(quizEventID uint) (CachedQuizResults, int, error) {
	var quizEvent models.QuizEvent
	if err := db.DB.First(&quizEvent, quizEventID).Error; err != nil {
		return CachedQuizResults{}, http.StatusNotFound, err
	}

	var results []models.EventResult
	if err := db.DB.Preload("User").Preload("User.UserDetails").
		Where("quiz_event_id = ?", quizEventID).
		Order("exp_score DESC, updated_at ASC").
		Find(&results).Error; err != nil {
		return CachedQuizResults{}, http.StatusInternalServerError, err
	}

	summaryLeaderboard := make([]LeaderboardEntry, 0, len(results))
	rankIdxByUser := make(map[uint]int, len(results))
	rawExtraByUser := make(map[uint][]byte, len(results))

	var totalScore, highestScore int
	questionStats := make(map[int]map[string]any)
	timeSums := make(map[int]float64)
	timeCounts := make(map[int]int)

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

		totalScore += res.ExpScore
		if res.ExpScore > highestScore {
			highestScore = res.ExpScore
		}

		var summaryExtra map[string]any
		if res.ExtraInfoJson != nil && len(*res.ExtraInfoJson) > 0 {
			rawCopy := make([]byte, len(*res.ExtraInfoJson))
			copy(rawCopy, *res.ExtraInfoJson)
			rawExtraByUser[res.UserID] = rawCopy

			var fullExtra struct {
				CorrectCount        int `json:"correct_count"`
				WrongCount          int `json:"wrong_count"`
				TotalQuestions      int `json:"total_questions"`
				IntegrityViolations int `json:"integrity_violations"`
				QuestionBreakdown   []struct {
					QuestionID    int     `json:"question_id"`
					Text          string  `json:"text"`
					Type          string  `json:"type"`
					Correct       bool    `json:"correct"`
					Unanswered    bool    `json:"unanswered"`
					StudentAnswer any     `json:"student_answer"`
					TimeTakenSec  float64 `json:"time_taken_sec"`
				} `json:"question_breakdown"`
			}
			if json.Unmarshal(rawCopy, &fullExtra) == nil {
				summaryExtra = map[string]any{
					"correct_count":        fullExtra.CorrectCount,
					"wrong_count":          fullExtra.WrongCount,
					"total_questions":      fullExtra.TotalQuestions,
					"integrity_violations": fullExtra.IntegrityViolations,
				}
				for _, item := range fullExtra.QuestionBreakdown {
					qID := item.QuestionID
					stat, exists := questionStats[qID]
					if !exists {
						stat = map[string]any{
							"question_id":         qID,
							"text":                item.Text,
							"type":                item.Type,
							"correct":             0,
							"attempts":            0,
							"option_distribution": make(map[string]int),
						}
						questionStats[qID] = stat
					}
					stat["attempts"] = stat["attempts"].(int) + 1
					if item.Correct {
						stat["correct"] = stat["correct"].(int) + 1
					}
					if item.TimeTakenSec > 0 {
						timeSums[qID] += item.TimeTakenSec
						timeCounts[qID]++
					}
					dist := stat["option_distribution"].(map[string]int)
					if item.Unanswered {
						dist["Unanswered"]++
					} else if item.StudentAnswer != nil {
						switch v := item.StudentAnswer.(type) {
						case []any:
							for _, ch := range v {
								label := strings.TrimSpace(toStringSimple(ch))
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
							dist[toStringSimple(v)]++
						}
					}
				}
			}
		}

		rankIdxByUser[res.UserID] = idx
		summaryLeaderboard = append(summaryLeaderboard, LeaderboardEntry{
			Rank:          idx + 1,
			UserID:        res.UserID,
			Email:         email,
			FullName:      fullName,
			ExpScore:      res.ExpScore,
			ExtraInfoJson: summaryExtra,
		})
	}

	for qID, stat := range questionStats {
		att := stat["attempts"].(int)
		corr := stat["correct"].(int)
		diff := 0.0
		if att > 0 {
			diff = float64((corr*1000)/att) / 1000.0
			if att > 0 {
				diff = float64(int((float64(corr)/float64(att))*1000+0.5)) / 1000.0
			}
		}
		avgT := 0.0
		if cnt := timeCounts[qID]; cnt > 0 {
			avgT = float64(int((timeSums[qID]/float64(cnt))*100+0.5)) / 100.0
		}
		stat["difficulty_index"] = diff
		stat["avg_time_sec"] = avgT
	}

	avgScore := 0.0
	if len(results) > 0 {
		avgScore = float64(totalScore) / float64(len(results))
	}

	qStatsBytes, err := json.Marshal(questionStats)
	if err != nil {
		qStatsBytes = []byte("{}")
	}

	var totalPossiblePoints int
	settings := DefaultQuizSettings()
	questionMeta := make(map[int]map[string]any)
	if quizJson, jsonErr := quizEvent.GetQuizJsonFileMap(); jsonErr == nil {
		settings = ExtractQuizSettings(quizJson)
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

	return CachedQuizResults{
		QuizEvent:           quizEvent,
		Settings:            settings,
		TotalParticipants:   len(results),
		AverageScore:        avgScore,
		HighestScore:        highestScore,
		TotalPossiblePoints: totalPossiblePoints,
		QuestionStats:       json.RawMessage(qStatsBytes),
		QuestionMeta:        questionMeta,
		SummaryLeaderboard:  summaryLeaderboard,
		RankIdxByUser:       rankIdxByUser,
		RawExtraByUser:      rawExtraByUser,
		expiresAt:           time.Now().Add(defaultCacheTTL).UnixNano(),
	}, http.StatusOK, nil
}

func toStringSimple(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}
