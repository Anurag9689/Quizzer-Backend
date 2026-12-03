package models

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	QuizEventName string        `gorm:"not null;size:2048" json:"quiz_event_name"`
	QuizJsonFile  string        `gorm:"not null;size:2048" json:"quiz_json_file"`
	ChannelCode   *string       `gorm:"size:64;index" json:"channel_code"`
	Status        string        `gorm:"size:32;default:pending" json:"status"`
	UserID        uint          `gorm:"index" json:"user_id"`
	EventResults  []EventResult `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" json:"event_results,omitempty"`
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

func (quizEvent *QuizEvent) GetQuizJsonFileMap() (map[string]any, error) {
	fileData, err := os.ReadFile(quizEvent.QuizJsonFile)
	if err != nil {
		return nil, err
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

	quizEvent.QuizJsonFile = quizJsonFile
	return &quizJsonFile, nil
}
