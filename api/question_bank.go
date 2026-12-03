package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/mux"
	"gorm.io/datatypes"
)

func ListQuestionBankHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}
	if user.UserType != "teacher" && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: teachers and admins only")
		return
	}

	query := db.DB.Model(&models.QuestionBankItem{}).Order("created_at DESC")
	if user.UserType != "admin" {
		query = query.Where("owner_id = ?", user.ID)
	}
	if course := strings.TrimSpace(r.URL.Query().Get("course")); course != "" {
		query = query.Where("LOWER(course) = ?", strings.ToLower(course))
	}
	if qType := strings.TrimSpace(r.URL.Query().Get("type")); qType != "" {
		query = query.Where("question_type = ?", strings.ToLower(qType))
	}
	if tag := strings.TrimSpace(r.URL.Query().Get("tag")); tag != "" {
		query = query.Where("LOWER(tags) LIKE ?", "%"+strings.ToLower(tag)+"%")
	}

	var items []models.QuestionBankItem
	if err := query.Find(&items).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to query question bank")
		return
	}

	utils.WriteJSON(w, http.StatusOK, items)
}

func CreateQuestionBankHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}
	if user.UserType != "teacher" && user.UserType != "admin" {
		utils.WriteError(w, http.StatusForbidden, "Forbidden: teachers and admins only")
		return
	}

	var req struct {
		Title        string         `json:"title"`
		Course       string         `json:"course"`
		Tags         string         `json:"tags"`
		QuestionJson map[string]any `json:"question_json"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if req.QuestionJson == nil {
		utils.WriteError(w, http.StatusBadRequest, "question_json is required")
		return
	}

	if rawHTML, ok := req.QuestionJson["content_html"].(string); ok && strings.TrimSpace(rawHTML) != "" {
		clean := utils.SanitizeRichHTML(rawHTML)
		req.QuestionJson["content_html"] = clean
		if txt, _ := req.QuestionJson["text"].(string); strings.TrimSpace(txt) == "" {
			req.QuestionJson["text"] = utils.StripHTMLToPlainText(clean)
		}
	}
	if expHTML, ok := req.QuestionJson["explanation_html"].(string); ok && strings.TrimSpace(expHTML) != "" {
		req.QuestionJson["explanation_html"] = utils.SanitizeRichHTML(expHTML)
	}
	if opts, ok := req.QuestionJson["options"].([]any); ok {
		for _, rawOpt := range opts {
			if optMap, ok := rawOpt.(map[string]any); ok {
				if optHTML, ok := optMap["html"].(string); ok && strings.TrimSpace(optHTML) != "" {
					optMap["html"] = utils.SanitizeRichHTML(optHTML)
				}
			}
		}
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		if txt, ok := req.QuestionJson["text"].(string); ok && strings.TrimSpace(txt) != "" {
			title = strings.TrimSpace(txt)
		} else {
			title = "Untitled Question"
		}
	}
	if len(title) > 200 {
		title = title[:200]
	}

	rawType, _ := req.QuestionJson["type"].(string)
	qType := strings.TrimSpace(strings.ToLower(rawType))
	if qType == "" {
		qType = "mcq"
	}

	rawBytes, err := json.Marshal(req.QuestionJson)
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, "Failed to encode question JSON")
		return
	}
	j := datatypes.JSON(rawBytes)

	item := models.QuestionBankItem{
		OwnerID:      user.ID,
		Title:        title,
		Course:       strings.TrimSpace(req.Course),
		Tags:         strings.TrimSpace(req.Tags),
		QuestionType: qType,
		QuestionJSON: &j,
	}

	if err := db.DB.Create(&item).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to save question to bank")
		return
	}

	utils.RecordAudit(user, "bank.create", "question_bank", item.ID, map[string]any{
		"question_type": qType,
		"course":        item.Course,
	})

	utils.WriteJSON(w, http.StatusCreated, item)
}

func DeleteQuestionBankHandler(w http.ResponseWriter, r *http.Request) {
	user, status, err := utils.AuthorizeUser(r)
	if err != nil {
		utils.WriteError(w, status, err.Error())
		return
	}

	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || id <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid question bank ID")
		return
	}

	var item models.QuestionBankItem
	if err := db.DB.First(&item, id).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "Question bank item not found")
		return
	}
	if user.UserType != "admin" && item.OwnerID != user.ID {
		utils.WriteError(w, http.StatusForbidden, "Forbidden")
		return
	}

	if err := db.DB.Delete(&item).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to delete bank item")
		return
	}

	utils.RecordAudit(user, "bank.delete", "question_bank", item.ID, nil)
	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "Question removed from bank"})
}
