package utils

import (
	"encoding/json"
	"net/http"
	"os"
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
	secretKeyValue  atomic.Value
	verboseLogsFlag atomic.Bool

	userShards     [numCacheShards]userCacheShard
	tokenShards    [numCacheShards]tokenCacheShard
	quizIDShards   [numCacheShards]quizIDCacheShard
	quizCodeShards [numCacheShards]quizCodeCacheShard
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
	}
}

func RefreshEnvCache() {
	secret := os.Getenv("SECRET_KEY")
	secretKeyValue.Store([]byte(secret))
	verbose := strings.EqualFold(strings.TrimSpace(os.Getenv("VERBOSE_LOGS")), "true")
	verboseLogsFlag.Store(verbose)
	socManager.SetVerboseLogging(verbose)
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
