# Quizzer Backend

Go HTTP + WebSocket backend for **Quizzer**, a real-time online quiz platform with **Admin**, **Teacher**, and **Student** roles, OTP email workflows, live quiz hosting, auto-grading (MCQ, MSQ, Numeric), and leaderboards.

- **Companion Frontend:** `Quizzer-Frontend` (React + Vite)

## Key Features

- **Role-Based Auth & OTP Lifecycle:** Registration with 6-digit OTP verification (`/register`, `/verify-email`), JWT authentication (`/login`), forgot/change password with OTP (`/forgot-password`, `/change-password`), and self-service profile updates (`/user/profile`).
- **Flexible Storage Backends:** Zero-setup pure-Go SQLite (`DB_DRIVER=sqlite` via `github.com/glebarez/sqlite`) for local development and tests, or MySQL (`DB_DRIVER=mysql` via `gorm.io/driver/mysql`) for production deployments.
- **Teacher Quiz Lifecycle:** Create quiz events with JSON definitions (`MCQ`, `MSQ`, `Numeric` questions, configurable points and duration), generate room channel codes, start/end quizzes manually or via auto-expiration timer, monitor participants live, and fetch ranked analytics (`GET /quiz/{id}/results`).
- **Student Participation & Scoring:** Join rooms via channel code (`POST /quiz/join` with answer-sanitized question payloads), submit answers over WebSockets in real time, receive immediate acknowledgments (`answer_ack`), and view historical attempts (`GET /student/results`).
- **Real-Time WebSocket Rooms (`/ws`):** Gorilla WebSocket room manager (`socManager`) supporting live participant updates (`students_update`), per-question progress (`answer_update`), mid-quiz reconnect state recovery, teacher kick enforcement (`remove_clients` / `remove_client`), and synchronized leaderboard broadcasts (`end_quiz_event`).
- **Admin CRUD APIs:** Protected admin-only management endpoints for `User`, `UserDetails`, `QuizEvent`, and `EventResult`, including `include_deleted=true` listing and soft-delete restoration (`deleted_at: null`).

## Tech Stack

- **Language:** Go `1.23+`
- **Routing & Realtime:** `github.com/gorilla/mux`, `github.com/gorilla/websocket`
- **ORM & Databases:** `gorm.io/gorm`, `gorm.io/datatypes`, `github.com/glebarez/sqlite`, `gorm.io/driver/mysql`
- **Auth & Security:** `github.com/golang-jwt/jwt/v5`, `golang.org/x/crypto` (`bcrypt`), `crypto/rand` OTPs

## Project Structure

```text
backend/
├── .env.example        # Environment configuration template (SQLite or MySQL)
├── .gitignore
├── README.md
├── go.mod / go.sum
├── main.go             # Router, CORS middleware, /health, HTTP server entrypoint
├── main_test.go        # Auth/OTP, RBAC, grading unit, and live WS end-to-end tests
├── api/
│   ├── api.go          # Auth, OTP, profile, and Admin CRUD handlers
│   ├── quiz.go         # Quiz detail and leaderboard/question analytics handlers
│   ├── student.go      # Room join and student result history handlers
│   └── teacher.go      # Quiz creation, listing, start/end lifecycle handlers
├── db/db.go            # GORM initialization (SQLite & MySQL) and AutoMigrate
├── models/models.go    # User, UserDetails, QuizEvent, EventResult + quiz JSON I/O
├── socManager/         # Thread-safe room/client registry, kick & timer management
├── sockets/handler.go  # Authenticated WebSocket handler & end-of-quiz finalizer
└── utils/util.go       # JWT helpers, response helpers, grading, and leaderboard builder
```

## Quick Start

1. **Configure environment variables:**

   ```bash
   cp .env.example .env
   ```

   With the defaults in `.env.example` (`DB_DRIVER=sqlite`, `SEND_OTP_FLAG=no`), no external database or SMTP server is required for local development.

2. **Install dependencies and start the server:**

   ```bash
   go mod download
   go run .
   ```

   The API and WebSocket server listens on `:${PORT}` (default `:8080`). Verify with:

   ```bash
   curl http://localhost:8080/health
   ```

## Environment Variables (`.env.example`)

| Variable | Default | Description |
|---|---|---|
| `DB_DRIVER` | `sqlite` | Database backend: `sqlite` or `mysql` |
| `SQLITE_PATH` | `quizzer.db` | File path when `DB_DRIVER=sqlite` |
| `DB_USER`, `DB_PASS`, `DB_HOST`, `DB_PORT`, `DB_NAME` | — | MySQL connection settings when `DB_DRIVER=mysql` |
| `EMAIL_FROM`, `EMAIL_PASSWORD`, `EMAIL_HOST`, `EMAIL_PORT` | — | SMTP settings for OTP delivery |
| `SEND_OTP_FLAG` | `no` | Set to `yes` to send OTP emails via SMTP; otherwise returns OTP in API JSON for local dev |
| `SECRET_KEY` | — | HMAC signing secret for JWT authentication |
| `ADMIN_KEY` | — | Secret key required to self-register as `admin` |
| `QUIZ_JSONS_DIR` | `quiz_jsons` | Directory where quiz definition JSON files are stored |
| `DOMAIN`, `PORT` | `0.0.0.0`, `8080` | Server bind host/port |
| `CORS_ALLOWED_ORIGINS` | `*` | Comma-separated allowed origins (or `*`) |

## HTTP API Overview

| Group | Endpoints |
|---|---|
| **Health** | `GET /health` |
| **Auth & Profile** | `POST /register`, `POST /verify-email`, `POST /login`, `POST /forgot-password`, `POST /change-password`, `GET /user/profile`, `PUT/PATCH /user/profile` |
| **Teacher & Quiz** | `GET /teacher/quiz-events`, `POST /quiz`, `GET /quiz/{id}`, `POST /quiz/{id}/start`, `POST /quiz/{id}/end`, `GET /quiz/{id}/results` |
| **Student** | `POST /quiz/join`, `GET /student/results` |
| **Admin CRUD** | `POST/GET/PATCH/DELETE` under `/user/*`, `/user-detail/*`, `/quiz-event/*`, `/event-result/*` |

## WebSocket Protocol (`/ws?channel_code=<code>&token=<jwt>`)

- **Client -> Server:** `get_clients` (host), `remove_clients` (host kick list), `answer` (student per-question answer), `exit_event` (student leave)
- **Server -> Client:** `room_joined`, `students_update`, `start_quiz_event` (sanitized questions + `start_time`/`end_time`), `answer_ack`, `answer_update` (to host), `remove_client`, `end_quiz_event` (final ranked leaderboard), `error`

## Running Tests

Run the full test suite (Auth/OTP, RBAC, scoring engine, and live WebSocket end-to-end lifecycle) with the Go race detector:

```bash
go test -race -v ./...
```
