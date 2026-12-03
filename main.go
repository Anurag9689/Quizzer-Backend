package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"OnlineQuizSystem/api"
	"OnlineQuizSystem/db"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"

	"github.com/gorilla/mux"
)

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedOrigins := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS"))
		if allowedOrigins == "" {
			allowedOrigins = "*"
		}

		origin := r.Header.Get("Origin")
		if allowedOrigins == "*" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else if origin != "" {
			for _, candidate := range strings.Split(allowedOrigins, ",") {
				if strings.TrimSpace(candidate) == origin {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
					break
				}
			}
		}

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Max-Age", "86400")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func NewRouter() http.Handler {
	router := mux.NewRouter()

	router.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		utils.WriteJSON(w, http.StatusOK, map[string]string{
			"status": "healthy",
			"driver": db.ActiveDriver(),
		})
	}).Methods("GET")

	// Auth APIs
	router.HandleFunc("/register", api.RegisterHandler).Methods("POST")
	router.HandleFunc("/verify-email", api.VerifyEmailHandler).Methods("POST")
	router.HandleFunc("/login", api.LoginHandler).Methods("POST")
	router.HandleFunc("/forgot-password", api.ForgotPasswordHandler).Methods("POST")
	router.HandleFunc("/change-password", api.ChangePasswordHandler).Methods("POST")

	// Current user profile
	router.HandleFunc("/user/profile", api.RetrieveCurrentUserProfileHandler).Methods("GET")
	router.HandleFunc("/user/profile", api.UpdateCurrentUserProfileHandler).Methods("PUT", "PATCH")

	// Admin User model APIs
	router.HandleFunc("/user/create", api.CreateUserHandler).Methods("POST")
	router.HandleFunc("/user/list", api.RetrieveUserListHandler).Methods("GET")
	router.HandleFunc("/user/detail", api.RetrieveUserDetailHandler).Methods("GET")
	router.HandleFunc("/user/update", api.UpdateUserPatchHandler).Methods("PATCH")
	router.HandleFunc("/user/delete", api.SoftDeleteUserHandler).Methods("DELETE")

	// UserDetails model APIs
	router.HandleFunc("/user-detail/create", api.CreateUserDetailsHandler).Methods("POST")
	router.HandleFunc("/user-detail/list", api.RetrieveUserDetailsListHandler).Methods("GET")
	router.HandleFunc("/user-detail/detail", api.RetrieveUserDetailsDetailHandler).Methods("GET")
	router.HandleFunc("/user-detail/update", api.UpdateUserDetailsPatchHandler).Methods("PATCH")
	router.HandleFunc("/user-detail/delete", api.SoftDeleteUserDetailsHandler).Methods("DELETE")

	// QuizEvent model APIs
	router.HandleFunc("/quiz-event/create", api.CreateQuizEventHandler).Methods("POST")
	router.HandleFunc("/quiz-event/list", api.RetrieveQuizEventListHandler).Methods("GET")
	router.HandleFunc("/quiz-event/detail", api.RetrieveQuizEventDetailHandler).Methods("GET")
	router.HandleFunc("/quiz-event/update", api.UpdateQuizEventPatchHandler).Methods("PATCH")
	router.HandleFunc("/quiz-event/delete", api.SoftDeleteQuizEventHandler).Methods("DELETE")

	// EventResult model APIs
	router.HandleFunc("/event-result/create", api.CreateEventResultHandler).Methods("POST")
	router.HandleFunc("/event-result/list", api.RetrieveEventResultListHandler).Methods("GET")
	router.HandleFunc("/event-result/detail", api.RetrieveEventResultDetailHandler).Methods("GET")
	router.HandleFunc("/event-result/update", api.UpdateEventResultPatchHandler).Methods("PATCH")
	router.HandleFunc("/event-result/delete", api.SoftDeleteEventResultHandler).Methods("DELETE")

	// Teacher & Quiz lifecycle APIs
	router.HandleFunc("/teacher/quiz-events", api.ListTeacherQuizEvents).Methods("GET")
	router.HandleFunc("/quiz", api.CreateQuizEvent).Methods("POST")
	router.HandleFunc("/quiz/join", api.JoinQuizEvent).Methods("POST")
	router.HandleFunc("/quiz/{id}", api.GetQuizDetail).Methods("GET")
	router.HandleFunc("/quiz/{id}", api.UpdateQuizEventFull).Methods("PUT")
	router.HandleFunc("/quiz/{id}/clone", api.CloneQuizEvent).Methods("POST")
	router.HandleFunc("/quiz/{id}/start", api.StartQuiz).Methods("GET", "POST")
	router.HandleFunc("/quiz/{id}/pause", api.PauseQuiz).Methods("POST")
	router.HandleFunc("/quiz/{id}/resume", api.ResumeQuiz).Methods("POST")
	router.HandleFunc("/quiz/{id}/extend", api.ExtendQuizTime).Methods("POST")
	router.HandleFunc("/quiz/{id}/advance", api.AdvanceQuestion).Methods("POST")
	router.HandleFunc("/quiz/{id}/submit", api.SubmitQuizAttempt).Methods("POST")
	router.HandleFunc("/quiz/{id}/settings", api.UpdateQuizSettings).Methods("PATCH")
	router.HandleFunc("/quiz/{id}/end", api.EndQuiz).Methods("GET", "POST")
	router.HandleFunc("/quiz/{id}/results", api.GetQuizResults).Methods("GET")

	// Question Bank APIs
	router.HandleFunc("/question-bank", api.ListQuestionBankHandler).Methods("GET")
	router.HandleFunc("/question-bank", api.CreateQuestionBankHandler).Methods("POST")
	router.HandleFunc("/question-bank/{id}", api.DeleteQuestionBankHandler).Methods("DELETE")

	// Media upload & serving APIs
	router.HandleFunc("/media/upload", api.UploadMediaHandler).Methods("POST")
	router.HandleFunc("/media/list", api.ListMediaHandler).Methods("GET")
	router.HandleFunc("/media/{uuid}", api.ServeMediaHandler).Methods("GET")
	router.HandleFunc("/media/{uuid}", api.DeleteMediaHandler).Methods("DELETE")

	// Admin overview, live monitoring & audit logs
	router.HandleFunc("/admin/overview", api.AdminOverviewHandler).Methods("GET")
	router.HandleFunc("/admin/rooms/live", api.AdminLiveRoomsHandler).Methods("GET")
	router.HandleFunc("/admin/audit-logs", api.AdminAuditLogsHandler).Methods("GET")
	router.HandleFunc("/admin/users/{id}/activity", api.AdminUserInspectorHandler).Methods("GET")

	// Student APIs
	router.HandleFunc("/student/results", api.GetStudentResults).Methods("GET")

	// Real-time WebSocket endpoint
	router.HandleFunc("/ws", sockets.HandleWS)

	return corsMiddleware(router)
}

func main() {
	db.DB = db.Init()
	sockets.RestoreActiveRoomsFromDB()
	addr := utils.GetServerBindAddr()
	fmt.Printf("Quizzer-Backend server listening on %s (driver=%s)\n", addr, db.ActiveDriver())
	log.Fatal(http.ListenAndServe(addr, NewRouter()))
}
