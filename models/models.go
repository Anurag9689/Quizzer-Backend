package models

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type User struct {
	gorm.Model
	Email        string        `gorm:"unique;not null;size:256" json:"email"`
	Password     string        `gorm:"not null;size:768" json:"-"`
	UserType     string        `gorm:"not null;size:16" json:"user_type"`
	UserDetails  UserDetails   `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"user_details"`
	QuizEvents   []QuizEvent   `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"quiz_events,omitempty"`
	EventResults []EventResult `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"event_results,omitempty"`
}

type UserDetails struct {
	gorm.Model
	FullName      string          `gorm:"not null;size:256" json:"full_name"`
	Profession    *string         `gorm:"size:256" json:"profession"`
	BriefIntro    *string         `gorm:"type:TEXT" json:"brief_intro"`
	ProfileImage  *string         `json:"profile_image"`
	Department    *string         `gorm:"size:256" json:"department"`
	ExtraInfoJson *datatypes.JSON `json:"extra_json_info"`
	UserID        uint            `gorm:"uniqueIndex" json:"user_id"`
	User          *User           `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"-"`
}

type QuizEvent struct {
	gorm.Model
	QuizEventName    string          `gorm:"not null;size:2048" json:"quiz_event_name"`
	QuizJsonFile     string          `gorm:"not null;size:2048" json:"quiz_json_file"`
	ChannelCode      *string         `gorm:"size:64;index" json:"channel_code"`
	Status           string          `gorm:"size:32;default:pending" json:"status"`
	Course           string          `gorm:"size:128;index" json:"course"`
	Tags             string          `gorm:"size:512" json:"tags"`
	AccessPasscode   string          `gorm:"size:64" json:"access_passcode,omitempty"`
	ScheduledStartAt *time.Time      `json:"scheduled_start_at,omitempty"`
	RoomStateJSON    *datatypes.JSON `json:"-"`
	UserID           uint            `gorm:"index" json:"user_id"`
	EventResults     []EventResult   `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"event_results,omitempty"`
}

type EventResult struct {
	gorm.Model
	UserID        uint            `gorm:"uniqueIndex:idx_user_quiz;not null" json:"user_id"`
	QuizEventID   uint            `gorm:"uniqueIndex:idx_user_quiz;not null" json:"quiz_event_id"`
	QuizEvent     QuizEvent       `gorm:"foreignKey:QuizEventID" json:"quiz_event,omitempty"`
	ExpScore      int             `json:"exp_score"`
	ExtraInfoJson *datatypes.JSON `json:"extra_json_info"`
	User          *User           `gorm:"foreignKey:UserID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"user,omitempty"`
}

type MediaAsset struct {
	gorm.Model
	UUID         string `gorm:"uniqueIndex;not null;size:64" json:"uuid"`
	OwnerID      uint   `gorm:"index;not null" json:"owner_id"`
	OriginalName string `gorm:"not null;size:512" json:"original_name"`
	StoredPath   string `gorm:"not null;size:1024" json:"-"`
	MimeType     string `gorm:"not null;size:128" json:"mime_type"`
	MediaKind    string `gorm:"not null;size:32" json:"media_kind"`
	SizeBytes    int64  `json:"size_bytes"`
	URL          string `gorm:"-" json:"url"`
}

func (m *MediaAsset) AfterFind(_ *gorm.DB) error {
	if m.UUID != "" {
		m.URL = "/media/" + m.UUID
	}
	return nil
}

type AuditLog struct {
	gorm.Model
	ActorID     uint            `gorm:"index;not null" json:"actor_id"`
	ActorEmail  string          `gorm:"size:256" json:"actor_email"`
	Action      string          `gorm:"index;not null;size:64" json:"action"`
	TargetType  string          `gorm:"index;size:64" json:"target_type"`
	TargetID    uint            `gorm:"index" json:"target_id"`
	DetailsJSON *datatypes.JSON `json:"details_json"`
}

type QuestionBankItem struct {
	gorm.Model
	OwnerID      uint            `gorm:"index;not null" json:"owner_id"`
	Title        string          `gorm:"not null;size:512" json:"title"`
	Course       string          `gorm:"size:128;index" json:"course"`
	Tags         string          `gorm:"size:512" json:"tags"`
	QuestionType string          `gorm:"not null;size:32;index" json:"question_type"`
	QuestionJSON *datatypes.JSON `json:"question_json"`
}

var (
	quizFileCacheMu    sync.RWMutex
	quizFileBytesCache = make(map[string][]byte)
)

func ClearQuizFileCache() {
	quizFileCacheMu.Lock()
	quizFileBytesCache = make(map[string][]byte)
	quizFileCacheMu.Unlock()
}

func (quizEvent *QuizEvent) GetQuizJsonFileMap() (map[string]any, error) {
	quizFileCacheMu.RLock()
	fileData, ok := quizFileBytesCache[quizEvent.QuizJsonFile]
	quizFileCacheMu.RUnlock()

	if !ok {
		var err error
		fileData, err = os.ReadFile(quizEvent.QuizJsonFile)
		if err != nil {
			return nil, err
		}
		quizFileCacheMu.Lock()
		quizFileBytesCache[quizEvent.QuizJsonFile] = fileData
		quizFileCacheMu.Unlock()
	}

	var data map[string]any
	if err := json.Unmarshal(fileData, &data); err != nil {
		return nil, err
	}

	return data, nil
}

func (quizEvent *QuizEvent) SetQuizJsonFileMap(dataMap map[string]any) (*string, error) {
	jsonDir := strings.TrimSpace(os.Getenv("QUIZ_JSONS_DIR"))
	if jsonDir == "" {
		jsonDir = "quiz_jsons"
	}

	if err := os.MkdirAll(jsonDir, 0755); err != nil {
		return nil, err
	}

	quizJsonFile := quizEvent.QuizJsonFile
	if len(strings.TrimSpace(quizJsonFile)) == 0 {
		timeNs := strconv.FormatInt(time.Now().UnixNano(), 10)
		quizJsonFile = filepath.Join(jsonDir, fmt.Sprintf("%s.json", timeNs))
	}

	if statusVal, ok := dataMap["status"].(string); ok && strings.TrimSpace(statusVal) != "" {
		quizEvent.Status = strings.TrimSpace(statusVal)
	} else if quizEvent.Status == "" {
		quizEvent.Status = "pending"
	}

	jsonData, err := json.MarshalIndent(dataMap, "", "  ")
	if err != nil {
		return nil, err
	}

	if err := os.WriteFile(quizJsonFile, jsonData, 0644); err != nil {
		return nil, err
	}

	quizFileCacheMu.Lock()
	quizFileBytesCache[quizJsonFile] = jsonData
	quizFileCacheMu.Unlock()

	quizEvent.QuizJsonFile = quizJsonFile
	return &quizJsonFile, nil
}
