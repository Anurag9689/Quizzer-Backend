# Quizzer Backend

Go HTTP + WebSocket backend for **Quizzer**, a real-time online quiz platform with **Admin** (hierarchical full-platform supervisor & co-host), **Teacher**, and **Student** roles, OTP workflows, live pause/resume & timer controls, question bank & draft/clone lifecycle, configurable grading & exam integrity, restart recovery, and item analysis.

- **Companion Frontend:** `Quizzer-Frontend` (React + Vite)

## Key Features

- **Role-Based Auth & OTP Lifecycle:** Registration with 6-digit OTP verification (`/register`, `/verify-email`), JWT authentication (`/login`), forgot/change password with OTP (`/forgot-password`, `/change-password`), and profile management (`/user/profile`).
- **Hierarchical Admin & Co-Host Privileges:** Platform overview KPIs (`/admin/overview`), live room registry (`/admin/rooms/live`), cross-teacher Co-Host WebSocket access (`/ws`), user activity inspector (`/admin/users/{id}/activity`), filterable audit log (`/admin/audit-logs`), and full CRUD + soft-delete restore across Users, Quiz Events, Event Results, and Media Assets.
- **Drafts, Editing, Cloning & Reusable Question Bank:** Save drafts (`status: "draft"`), edit quiz details/questions before launch (`PUT /quiz/{id}`), clone existing quizzes (`POST /quiz/{id}/clone`), store course/tags/scheduling/passcode metadata, and manage reusable questions (`GET/POST /question-bank`, `DELETE /question-bank/{id}`).
- **Expanded Question Types & Flexible Scoring:** Auto-grading for `mcq`, `msq` (with optional `partial_credit`), `true_false`, `short_answer` (exact, case-sensitive/insensitive, or regex matching), `numeric` (`±tolerance`), and per-question `negative_points`.
- **Live Host Controls, Pacing & Integrity:** Start, Pause/Resume (`QUIZ_PAUSED` frame enforcement), Extend Timer (`POST /quiz/{id}/extend`), Host-Paced Question Advance (`POST /quiz/{id}/advance`), Early Student Submission (`POST /quiz/{id}/submit` & WS `submit_quiz` with `ALREADY_SUBMITTED` guard), live announcements, tab-switch integrity telemetry, and Student × Question completion matrix.
- **Resilient State Recovery:** Server restart recovery persists active/paused room snapshots (`RoomStateJSON` + `RestoreActiveRoomsFromDB`), while WebSocket reconnects restore student `saved_answers`, submission locks, and room state.
- **Deep Item Analysis & Post-Quiz Visibility Controls:** Per-quiz visibility toggles (`PATCH /quiz/{id}/settings`), plus question-level `difficulty_index`, `avg_time_sec`, and `option_distribution` in `GET /quiz/{id}/results`.
- **Rich Question HTML Sanitization & Local Media Engine:** Server-side `bluemonday` HTML/LaTeX/media sanitization on save, paired with validated multipart media uploads (`POST /media/upload`, `GET /media/{uuid}`, `GET /media/list`, `DELETE /media/{uuid}`) supporting PNG, JPEG, GIF, WEBP, SVG (with CSP `sandbox` headers), MP4/WebM/OGV video, MP3/WAV/OGG/M4A audio, and PDF documents with HTTP `Range` support.
- **Flexible Storage Backends:** Zero-setup pure-Go SQLite (`DB_DRIVER=sqlite` via `github.com/glebarez/sqlite`) for local development and tests, or MySQL (`DB_DRIVER=mysql` via `gorm.io/driver/mysql`).

## Project Structure

```text
backend/
├── .dockerignore
├── .env.example        # Environment configuration template (SQLite/MySQL, media upload dir)
├── .gitignore
├── DEPLOY.md           # Production deployment guide (Vercel + GCP Always Free e2-micro)
├── Dockerfile          # Multi-stage static Go build for container / Cloud Run portability
├── README.md
├── SCALING.md          # Benchmarks, high-scale optimizations & 100k RPS production blueprint
├── deploy/             # Production Caddyfile, systemd unit, env template, backup & IAP deploy scripts
├── go.mod / go.sum
├── main.go             # Go ServeMux router, CORS middleware, /health, RestoreActiveRoomsFromDB, HTTP server
├── main_test.go        # Auth/OTP, RBAC, pause/resume, grading, question bank, recovery & race tests
├── scale_test.go       # 10k simultaneous rooms & 10k-participant mega-room race/scale tests
├── api/
│   ├── admin.go        # Admin overview, live room telemetry, user inspector & audit log handlers
│   ├── api.go          # Auth, OTP, profile, audit logging & Admin CRUD handlers
│   ├── media.go        # Media upload validation, local storage, Range serving & SVG sandboxing
│   ├── question_bank.go # Reusable question bank CRUD + HTML sanitization handlers
│   ├── quiz.go         # Start, Pause, Resume, Extend, Advance, Early Submit, and End handlers
│   ├── student.go      # Room join (with passcode & host self-join guard) and student history handlers
│   └── teacher.go      # Rich quiz CRUD/clone, settings updates, detail, and item-analysis results
├── cmd/
│   └── loadtest/       # Pure-Go HTTP & WebSocket stress-testing harness (cmd/loadtest/main.go)
├── db/db.go            # GORM initialization (SQLite WAL/PRAGMAs & MySQL pooling) and AutoMigrate
├── models/models.go    # User, UserDetails, QuizEvent, EventResult, MediaAsset, AuditLog, QuestionBankItem
├── socManager/         # Thread-safe room/multi-host registry, buffered WS pumps & pre-encoded broadcasts
├── sockets/handler.go  # Authenticated WebSocket handler, debounced persistence, matrix & finalizer
└── utils/
    ├── cache.go        # 64-shard RWMutex token/user/quiz caches + invalidation & env caching
    └── util.go         # JWT, 64-shard SessionStore, bluemonday HTML sanitizer, audit & grading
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
| `CORS_ALLOWED_ORIGINS` | `*` | Comma-separated allowed origins, wildcard subdomains (`https://*.vercel.app`), or `*` |

## HTTP API Overview

| Group | Endpoints |
|---|---|
| **Health** | `GET /health` |
| **Auth & Profile** | `POST /register`, `POST /verify-email`, `POST /login`, `POST /forgot-password`, `POST /change-password`, `GET /user/profile`, `PUT/PATCH /user/profile` |
| **Teacher & Quiz** | `GET /teacher/quiz-events`, `POST /quiz`, `GET /quiz/{id}`, `PUT /quiz/{id}`, `POST /quiz/{id}/clone`, `PATCH /quiz/{id}/settings`, `POST /quiz/{id}/start`, `POST /quiz/{id}/pause`, `POST /quiz/{id}/resume`, `POST /quiz/{id}/extend`, `POST /quiz/{id}/advance`, `POST /quiz/{id}/submit`, `POST /quiz/{id}/end`, `GET /quiz/{id}/results` |
| **Question Bank** | `GET /question-bank`, `POST /question-bank`, `DELETE /question-bank/{id}` |
| **Media Assets** | `POST /media/upload`, `GET /media/list`, `GET /media/{uuid}`, `DELETE /media/{uuid}` |
| **Student** | `POST /quiz/join`, `GET /student/results` |
| **Admin Hierarchy** | `GET /admin/overview`, `GET /admin/rooms/live`, `GET /admin/audit-logs`, `GET /admin/users/{id}/activity`, plus `/user/*`, `/user-detail/*`, `/quiz-event/*`, `/event-result/*` |

## WebSocket Protocol (`/ws?channel_code=<code>&token=<jwt>`)

- **Client -> Server:** `get_clients` (host), `remove_clients` (host kick), `host_announcement` (host live broadcast), `answer` (student per-question submission; rejected with `QUIZ_PAUSED` or `ALREADY_SUBMITTED`), `submit_quiz` (student early submission), `integrity_event` (tab-switch telemetry), `exit_event`
- **Server -> Client:** `room_joined` (includes `is_host`, pause state, `pacing_mode`, `submitted`, and `saved_answers`), `students_update` (includes `submitted_ids`, `violations`, `answered_matrix`), `start_quiz_event`, `pause_quiz_event`, `resume_quiz_event`, `timer_extended`, `question_changed`, `host_announcement`, `integrity_alert`, `student_submitted`, `submission_confirmed`, `answer_ack`, `answer_update` (broadcast to hosts), `remove_client`, `end_quiz_event`, `error` (`QUIZ_PAUSED`, `ALREADY_SUBMITTED`)

## Production Deployment

See [DEPLOY.md](DEPLOY.md) for the complete **$0/month** production runbook deploying `Quizzer-Frontend` on **Vercel** and `Quizzer-Backend` on **GCP Always Free (`e2-micro` IPv6 + Cloudflare Free + Caddy + systemd + Always Free GCS backups)**, plus Docker container instructions.

## Running Tests

```bash
go test -race -count=1 -v ./...
```

## Performance & Stress Testing

See [SCALING.md](SCALING.md) for the full optimization audit, measured Before vs After benchmarks, and the multi-node horizontal scaling blueprint for **100,000+ RPS** production traffic.

Run the built-in Go HTTP + WebSocket load generator against a running local server:

```bash
# Single-room stress test (256 HTTP workers + 500 concurrent WS students)
go run ./cmd/loadtest -target http://127.0.0.1:18080 -mode all -concurrency 256 -duration 10s -ws-students 500 -ws-answers 50

# Multi-room live WebSocket storm (e.g. 20 simultaneous rooms x 100 students = 2,020 WS)
go run ./cmd/loadtest -target http://127.0.0.1:18080 -mode multi-room -rooms 20 -ws-students 100 -ws-answers 20
```
