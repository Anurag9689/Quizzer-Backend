# Quizzer Backend

Go HTTP + WebSocket backend for **Quizzer**, a real-time online quiz platform with **Admin** (hierarchical full-platform supervisor & co-host), **Teacher**, and **Student** roles, OTP workflows, live pause/resume controls, rich multimedia/LaTeX sanitization, auto-grading, and teacher-controlled post-quiz review.

- **Companion Frontend:** `Quizzer-Frontend` (React + Vite)

## Key Features

- **Role-Based Auth & OTP Lifecycle:** Registration with 6-digit OTP verification (`/register`, `/verify-email`), JWT authentication (`/login`), forgot/change password with OTP (`/forgot-password`, `/change-password`), and profile management (`/user/profile`).
- **Hierarchical Admin & Co-Host Privileges:** Platform overview KPIs (`/admin/overview`), live room registry (`/admin/rooms/live`), cross-teacher Co-Host WebSocket access (`/ws`), user activity inspector (`/admin/users/{id}/activity`), filterable audit log (`/admin/audit-logs`), and full CRUD + soft-delete restore across Users, Quiz Events, Event Results, and Media Assets.
- **Live Pause & Resume Lockout:** Teachers and Admins can pause an active quiz (`POST /quiz/{id}/pause` with an optional announcement reason) and resume (`POST /quiz/{id}/resume`), freezing the countdown timer, shifting `autoEndTimer`, subtracting paused durations from question timing stats, and rejecting student WebSocket answer frames (`QUIZ_PAUSED`) until resumed.
- **Teacher-Controlled Post-Quiz Student Review:** Per-quiz visibility settings (`PATCH /quiz/{id}/settings` controlling `allow_student_review`, `show_correct_answers`, `show_explanations`, `show_leaderboard`) strictly enforced server-side in `GET /quiz/{id}`, WebSocket payloads, and `GET /quiz/{id}/results`.
- **Rich Question HTML Sanitization & Local Media Engine:** Server-side `bluemonday` HTML/LaTeX/media sanitization on save, paired with validated multipart media uploads (`POST /media/upload`, `GET /media/{uuid}`, `GET /media/list`, `DELETE /media/{uuid}`) supporting PNG, JPEG, GIF, WEBP, SVG (with CSP `sandbox` headers), MP4/WebM/OGV video, MP3/WAV/OGG/M4A audio, and PDF documents with HTTP `Range` support.
- **Flexible Storage Backends:** Zero-setup pure-Go SQLite (`DB_DRIVER=sqlite` via `github.com/glebarez/sqlite`) for local development and tests, or MySQL (`DB_DRIVER=mysql` via `gorm.io/driver/mysql`).

## Project Structure

```text
backend/
├── .env.example        # Environment configuration template (SQLite/MySQL, media upload dir)
├── .gitignore
├── README.md
├── go.mod / go.sum
├── main.go             # Router, CORS middleware, /health, HTTP server entrypoint
├── main_test.go        # Auth/OTP, RBAC, pause/resume, review gating, admin co-host, media & WS tests
├── api/
│   ├── admin.go        # Admin overview, live room telemetry, user inspector & audit log handlers
│   ├── api.go          # Auth, OTP, profile, audit logging & Admin CRUD handlers
│   ├── media.go        # Media upload validation, local storage, Range serving & SVG sandboxing
│   ├── quiz.go         # Start, Pause, Resume, and End quiz lifecycle handlers
│   ├── student.go      # Room join (with host self-join guard) and student history handlers
│   └── teacher.go      # Rich quiz creation, settings updates, detail, and review-gated results
├── db/db.go            # GORM initialization (SQLite & MySQL) and AutoMigrate
├── models/models.go    # User, UserDetails, QuizEvent, EventResult, MediaAsset, AuditLog
├── socManager/         # Thread-safe room/multi-host registry, kick & pause/resume timers
├── sockets/handler.go  # Authenticated WebSocket handler, pause enforcement & finalizer
└── utils/util.go       # JWT, bluemonday HTML sanitizer, audit writer, grading & leaderboard
```

## Quick Start

1. **Configure environment variables:**

   ```bash
   cp .env.example .env
   ```

   With `.env.example` defaults (`DB_DRIVER=sqlite`, `SEND_OTP_FLAG=no`), no external database or SMTP server is required for local development.

2. **Start the server:**

   ```bash
   go run .
   ```

   Or force SQLite for a single run when `.env` points to MySQL:

   ```bash
   DB_DRIVER=sqlite go run .
   ```

## Environment Variables (`.env.example`)

| Variable | Default | Description |
|---|---|---|
| `DB_DRIVER` | `sqlite` | Database backend: `sqlite` or `mysql` |
| `SQLITE_PATH` | `quizzer.db` | SQLite database file path |
| `DB_USER`, `DB_PASS`, `DB_HOST`, `DB_PORT`, `DB_NAME` | — | MySQL connection settings |
| `EMAIL_FROM`, `EMAIL_PASSWORD`, `EMAIL_HOST`, `EMAIL_PORT` | — | SMTP settings for OTP emails |
| `SEND_OTP_FLAG` | `no` | `yes` sends via SMTP; otherwise returns OTP in API JSON for dev |
| `SECRET_KEY` | — | HMAC signing secret for JWT authentication |
| `ADMIN_KEY` | — | Secret key required for admin self-registration |
| `QUIZ_JSONS_DIR` | `quiz_jsons` | Directory storing quiz JSON definitions |
| `MEDIA_UPLOAD_DIR` | `uploads` | Directory storing uploaded image/SVG/video/audio/PDF assets |
| `MAX_UPLOAD_MB` | `25` | Maximum media upload size in MiB |
| `DOMAIN`, `PORT` | `0.0.0.0`, `8080` | Server bind host/port |
| `CORS_ALLOWED_ORIGINS` | `*` | Comma-separated allowed origins (or `*`) |

## HTTP API Overview

| Group | Endpoints |
|---|---|
| **Health** | `GET /health` |
| **Auth & Profile** | `POST /register`, `POST /verify-email`, `POST /login`, `POST /forgot-password`, `POST /change-password`, `GET /user/profile`, `PUT/PATCH /user/profile` |
| **Teacher & Quiz** | `GET /teacher/quiz-events`, `POST /quiz`, `GET /quiz/{id}`, `PATCH /quiz/{id}/settings`, `POST /quiz/{id}/start`, `POST /quiz/{id}/pause`, `POST /quiz/{id}/resume`, `POST /quiz/{id}/end`, `GET /quiz/{id}/results` |
| **Media Assets** | `POST /media/upload`, `GET /media/list`, `GET /media/{uuid}`, `DELETE /media/{uuid}` |
| **Student** | `POST /quiz/join`, `GET /student/results` |
| **Admin Hierarchy** | `GET /admin/overview`, `GET /admin/rooms/live`, `GET /admin/audit-logs`, `GET /admin/users/{id}/activity`, plus `/user/*`, `/user-detail/*`, `/quiz-event/*`, `/event-result/*` |

## WebSocket Protocol (`/ws?channel_code=<code>&token=<jwt>`)

- **Client -> Server:** `get_clients` (host), `remove_clients` (host kick), `answer` (student per-question submission; rejected with `QUIZ_PAUSED` while paused), `exit_event`
- **Server -> Client:** `room_joined` (includes `is_host` & pause state), `students_update`, `start_quiz_event`, `pause_quiz_event`, `resume_quiz_event`, `answer_ack`, `answer_update` (broadcast to hosts), `remove_client`, `end_quiz_event`, `error`

## Running Tests

```bash
go test -race -count=1 -v ./...
```
