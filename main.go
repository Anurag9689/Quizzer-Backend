package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"OnlineQuizSystem/api"
	"OnlineQuizSystem/db"
	"OnlineQuizSystem/sockets"
	"OnlineQuizSystem/utils"
)

type corsWildcardPattern struct {
	schemePrefix string // e.g. "https://"
	domainSuffix string // e.g. ".vercel.app"
}

func (p corsWildcardPattern) matches(origin string) bool {
	if len(origin) <= len(p.schemePrefix)+len(p.domainSuffix) {
		return false
	}
	if !strings.HasPrefix(origin, p.schemePrefix) || !strings.HasSuffix(origin, p.domainSuffix) {
		return false
	}
	sub := origin[len(p.schemePrefix) : len(origin)-len(p.domainSuffix)]
	if sub == "" || strings.HasPrefix(sub, ".") || strings.HasSuffix(sub, ".") {
		return false
	}
	if strings.ContainsAny(sub, "/?#@:\\ \t\r\n") {
		return false
	}
	return true
}

func corsMiddleware(next http.Handler) http.Handler {
	allowedOrigins := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS"))
	if allowedOrigins == "" {
		allowedOrigins = "*"
	}
	wildcard := allowedOrigins == "*"
	var allowedSet map[string]struct{}
	var wildcardPatterns []corsWildcardPattern
	if !wildcard {
		allowedSet = make(map[string]struct{})
		for _, candidate := range strings.Split(allowedOrigins, ",") {
			trimmed := strings.TrimRight(strings.TrimSpace(candidate), "/")
			if trimmed == "" {
				continue
			}
			if trimmed == "*" {
				wildcard = true
				break
			}
			if scheme, domain, ok := strings.Cut(trimmed, "://*."); ok {
				if (scheme == "http" || scheme == "https") && domain != "" && !strings.HasPrefix(domain, ".") && !strings.ContainsAny(domain, "/*?#@ \t") {
					wildcardPatterns = append(wildcardPatterns, corsWildcardPattern{
						schemePrefix: scheme + "://",
						domainSuffix: "." + domain,
					})
				}
				continue
			}
			allowedSet[trimmed] = struct{}{}
		}
	}

	isOriginAllowed := func(origin string) bool {
		if _, ok := allowedSet[origin]; ok {
			return true
		}
		for _, pattern := range wildcardPatterns {
			if pattern.matches(origin) {
				return true
			}
		}
		return false
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if wildcard {
			h.Set("Access-Control-Allow-Origin", "*")
		} else {
			h.Add("Vary", "Origin")
			if origin := r.Header.Get("Origin"); origin != "" && isOriginAllowed(origin) {
				h.Set("Access-Control-Allow-Origin", origin)
			}
		}

		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		h.Set("Access-Control-Max-Age", "86400")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func NewRouter() http.Handler {
	utils.RefreshEnvCache()
	mux := http.NewServeMux()

	healthBody, _ := json.Marshal(map[string]string{
		"status": "healthy",
		"driver": db.ActiveDriver(),
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(healthBody)
	})

	// Auth APIs
	mux.HandleFunc("POST /register", api.RegisterHandler)
	mux.HandleFunc("POST /verify-email", api.VerifyEmailHandler)
	mux.HandleFunc("POST /login", api.LoginHandler)
	mux.HandleFunc("POST /forgot-password", api.ForgotPasswordHandler)
	mux.HandleFunc("POST /change-password", api.ChangePasswordHandler)

	// Current user profile
	mux.HandleFunc("GET /user/profile", api.RetrieveCurrentUserProfileHandler)
	mux.HandleFunc("PUT /user/profile", api.UpdateCurrentUserProfileHandler)
	mux.HandleFunc("PATCH /user/profile", api.UpdateCurrentUserProfileHandler)

	// Admin User model APIs
	mux.HandleFunc("POST /user/create", api.CreateUserHandler)
	mux.HandleFunc("GET /user/list", api.RetrieveUserListHandler)
	mux.HandleFunc("GET /user/detail", api.RetrieveUserDetailHandler)
	mux.HandleFunc("PATCH /user/update", api.UpdateUserPatchHandler)
	mux.HandleFunc("DELETE /user/delete", api.SoftDeleteUserHandler)

	// UserDetails model APIs
	mux.HandleFunc("POST /user-detail/create", api.CreateUserDetailsHandler)
	mux.HandleFunc("GET /user-detail/list", api.RetrieveUserDetailsListHandler)
	mux.HandleFunc("GET /user-detail/detail", api.RetrieveUserDetailsDetailHandler)
	mux.HandleFunc("PATCH /user-detail/update", api.UpdateUserDetailsPatchHandler)
	mux.HandleFunc("DELETE /user-detail/delete", api.SoftDeleteUserDetailsHandler)

	// QuizEvent model APIs
	mux.HandleFunc("POST /quiz-event/create", api.CreateQuizEventHandler)
	mux.HandleFunc("GET /quiz-event/list", api.RetrieveQuizEventListHandler)
	mux.HandleFunc("GET /quiz-event/detail", api.RetrieveQuizEventDetailHandler)
	mux.HandleFunc("PATCH /quiz-event/update", api.UpdateQuizEventPatchHandler)
	mux.HandleFunc("DELETE /quiz-event/delete", api.SoftDeleteQuizEventHandler)

	// EventResult model APIs
	mux.HandleFunc("POST /event-result/create", api.CreateEventResultHandler)
	mux.HandleFunc("GET /event-result/list", api.RetrieveEventResultListHandler)
	mux.HandleFunc("GET /event-result/detail", api.RetrieveEventResultDetailHandler)
	mux.HandleFunc("PATCH /event-result/update", api.UpdateEventResultPatchHandler)
	mux.HandleFunc("DELETE /event-result/delete", api.SoftDeleteEventResultHandler)

	// Teacher & Quiz lifecycle APIs
	mux.HandleFunc("GET /teacher/quiz-events", api.ListTeacherQuizEvents)
	mux.HandleFunc("POST /quiz", api.CreateQuizEvent)
	mux.HandleFunc("POST /quiz/join", api.JoinQuizEvent)
	mux.HandleFunc("GET /quiz/{id}", api.GetQuizDetail)
	mux.HandleFunc("PUT /quiz/{id}", api.UpdateQuizEventFull)
	mux.HandleFunc("POST /quiz/{id}/clone", api.CloneQuizEvent)
	mux.HandleFunc("GET /quiz/{id}/start", api.StartQuiz)
	mux.HandleFunc("POST /quiz/{id}/start", api.StartQuiz)
	mux.HandleFunc("POST /quiz/{id}/pause", api.PauseQuiz)
	mux.HandleFunc("POST /quiz/{id}/resume", api.ResumeQuiz)
	mux.HandleFunc("POST /quiz/{id}/extend", api.ExtendQuizTime)
	mux.HandleFunc("POST /quiz/{id}/advance", api.AdvanceQuestion)
	mux.HandleFunc("POST /quiz/{id}/submit", api.SubmitQuizAttempt)
	mux.HandleFunc("PATCH /quiz/{id}/settings", api.UpdateQuizSettings)
	mux.HandleFunc("GET /quiz/{id}/end", api.EndQuiz)
	mux.HandleFunc("POST /quiz/{id}/end", api.EndQuiz)
	mux.HandleFunc("GET /quiz/{id}/results", api.GetQuizResults)

	// Question Bank APIs
	mux.HandleFunc("GET /question-bank", api.ListQuestionBankHandler)
	mux.HandleFunc("POST /question-bank", api.CreateQuestionBankHandler)
	mux.HandleFunc("DELETE /question-bank/{id}", api.DeleteQuestionBankHandler)

	// Media upload & serving APIs
	mux.HandleFunc("POST /media/upload", api.UploadMediaHandler)
	mux.HandleFunc("GET /media/list", api.ListMediaHandler)
	mux.HandleFunc("GET /media/{uuid}", api.ServeMediaHandler)
	mux.HandleFunc("DELETE /media/{uuid}", api.DeleteMediaHandler)

	// Admin overview, live monitoring & audit logs
	mux.HandleFunc("GET /admin/overview", api.AdminOverviewHandler)
	mux.HandleFunc("GET /admin/rooms/live", api.AdminLiveRoomsHandler)
	mux.HandleFunc("GET /admin/audit-logs", api.AdminAuditLogsHandler)
	mux.HandleFunc("GET /admin/users/{id}/activity", api.AdminUserInspectorHandler)

	// Student APIs
	mux.HandleFunc("GET /student/results", api.GetStudentResults)

	// Real-time WebSocket endpoint
	mux.HandleFunc("/ws", sockets.HandleWS)

	return corsMiddleware(mux)
}

func main() {
	db.DB = db.Init()
	sockets.RestoreActiveRoomsFromDB()
	addr := utils.GetServerBindAddr()
	srv := &http.Server{
		Addr:              addr,
		Handler:           NewRouter(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stopCh
		log.Println("Shutting down server gracefully and flushing pending room state...")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("HTTP server shutdown error: %v", err)
		}
		sockets.FlushPendingPersists()
	}()

	fmt.Printf("Quizzer-Backend server listening on %s (driver=%s)\n", addr, db.ActiveDriver())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
