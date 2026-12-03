package api

import (
	"net/http"
	"strconv"
	"strings"

	"OnlineQuizSystem/db"
	"OnlineQuizSystem/models"
	"OnlineQuizSystem/socManager"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/mux"
)

func AdminOverviewHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	var allUsers []models.User
	_ = db.DB.Unscoped().Select("id, user_type, deleted_at").Find(&allUsers).Error
	userCounts := map[string]int64{
		"total":    0,
		"admins":   0,
		"teachers": 0,
		"students": 0,
		"deleted":  0,
	}
	for _, u := range allUsers {
		if u.DeletedAt.Valid {
			userCounts["deleted"]++
			continue
		}
		userCounts["total"]++
		switch u.UserType {
		case "admin":
			userCounts["admins"]++
		case "teacher":
			userCounts["teachers"]++
		case "student":
			userCounts["students"]++
		}
	}

	var allQuizzes []models.QuizEvent
	_ = db.DB.Unscoped().Select("id, status, deleted_at").Find(&allQuizzes).Error
	quizCounts := map[string]int64{
		"total":     0,
		"pending":   0,
		"active":    0,
		"paused":    0,
		"completed": 0,
		"deleted":   0,
	}
	for _, q := range allQuizzes {
		if q.DeletedAt.Valid {
			quizCounts["deleted"]++
			continue
		}
		quizCounts["total"]++
		switch q.Status {
		case "pending":
			quizCounts["pending"]++
		case "active":
			quizCounts["active"]++
		case "paused":
			quizCounts["paused"]++
		case "completed":
			quizCounts["completed"]++
		}
	}

	var resultCount int64
	_ = db.DB.Model(&models.EventResult{}).Count(&resultCount).Error

	var mediaAssets []models.MediaAsset
	_ = db.DB.Select("id, size_bytes").Find(&mediaAssets).Error
	var mediaBytes int64
	for _, m := range mediaAssets {
		mediaBytes += m.SizeBytes
	}

	snapshots := socManager.GetManager().GetAllRoomsSnapshot()
	liveRooms := 0
	liveStudents := 0
	liveHosts := 0
	for _, s := range snapshots {
		if !s.Ended {
			liveRooms++
			liveStudents += s.ConnectedStudents
			liveHosts += s.ConnectedHosts
		}
	}

	var recentAudit []models.AuditLog
	_ = db.DB.Order("created_at DESC").Limit(15).Find(&recentAudit).Error

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"users":   userCounts,
		"quizzes": quizCounts,
		"results": map[string]any{
			"total": resultCount,
		},
		"media": map[string]any{
			"count":       len(mediaAssets),
			"total_bytes": mediaBytes,
		},
		"live": map[string]any{
			"rooms":    liveRooms,
			"students": liveStudents,
			"hosts":    liveHosts,
		},
		"recent_audit": recentAudit,
	})
}

func AdminLiveRoomsHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	snapshots := socManager.GetManager().GetAllRoomsSnapshot()
	quizIDs := make([]uint, 0, len(snapshots))
	teacherIDs := make([]uint, 0, len(snapshots))
	for _, s := range snapshots {
		quizIDs = append(quizIDs, s.QuizEventID)
		teacherIDs = append(teacherIDs, s.TeacherID)
	}

	quizMap := make(map[uint]models.QuizEvent)
	if len(quizIDs) > 0 {
		var quizzes []models.QuizEvent
		if err := db.DB.Where("id IN ?", quizIDs).Find(&quizzes).Error; err == nil {
			for _, q := range quizzes {
				quizMap[q.ID] = q
			}
		}
	}

	teacherMap := make(map[uint]models.User)
	if len(teacherIDs) > 0 {
		var teachers []models.User
		if err := db.DB.Preload("UserDetails").Where("id IN ?", teacherIDs).Find(&teachers).Error; err == nil {
			for _, t := range teachers {
				teacherMap[t.ID] = t
			}
		}
	}

	out := make([]map[string]any, 0, len(snapshots))
	for _, s := range snapshots {
		q := quizMap[s.QuizEventID]
		t := teacherMap[s.TeacherID]
		hostName := t.UserDetails.FullName
		if hostName == "" {
			hostName = t.Email
		}
		out = append(out, map[string]any{
			"quiz_event_id":      s.QuizEventID,
			"quiz_event_name":    q.QuizEventName,
			"channel_code":       s.ChannelCode,
			"teacher_id":         s.TeacherID,
			"host_name":          hostName,
			"host_email":         t.Email,
			"status":             q.Status,
			"started":            s.Started,
			"paused":             s.Paused,
			"ended":              s.Ended,
			"pause_reason":       s.PauseReason,
			"remaining_ms":       s.RemainingMs,
			"connected_students": s.ConnectedStudents,
			"connected_hosts":    s.ConnectedHosts,
			"participant_count":  s.ParticipantCount,
		})
	}

	utils.WriteJSON(w, http.StatusOK, out)
}

func AdminAuditLogsHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	limit := 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			if parsed > 200 {
				parsed = 200
			}
			limit = parsed
		}
	}

	query := db.DB.Model(&models.AuditLog{}).Order("created_at DESC").Limit(limit)
	if action := strings.TrimSpace(r.URL.Query().Get("action")); action != "" {
		query = query.Where("action = ?", action)
	}

	var logs []models.AuditLog
	if err := query.Find(&logs).Error; err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "Failed to load audit logs")
		return
	}

	utils.WriteJSON(w, http.StatusOK, logs)
}

func AdminUserInspectorHandler(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireAdmin(w, r); !ok {
		return
	}

	userID, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || userID <= 0 {
		utils.WriteError(w, http.StatusBadRequest, "Invalid user ID")
		return
	}

	var target models.User
	if err := db.DB.Unscoped().Preload("UserDetails").First(&target, userID).Error; err != nil {
		utils.WriteError(w, http.StatusNotFound, "User not found")
		return
	}

	var hosted []models.QuizEvent
	_ = db.DB.Unscoped().Where("user_id = ?", target.ID).Order("created_at DESC").Find(&hosted).Error

	var results []models.EventResult
	_ = db.DB.Unscoped().Preload("QuizEvent").Where("user_id = ?", target.ID).Order("created_at DESC").Find(&results).Error

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"user":           target,
		"hosted_quizzes": hosted,
		"quiz_attempts":  results,
	})
}
