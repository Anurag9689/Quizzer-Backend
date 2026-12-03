# Quizzer Backend Scaling & Stress Testing Report

This document summarizes the single-node performance audit, optimizations applied, measured Before vs After stress benchmarks using the bundled Go load generator (`cmd/loadtest`), and the production architecture needed to sustain **100,000+ RPS** horizontally.

---

## 1. Running the Bundled Stress Harness (`cmd/loadtest`)

Start the backend server in a clean test workspace (with `ulimit -n` raised for high WebSocket / HTTP connection counts):

```bash
ulimit -n 65535
DB_DRIVER=sqlite \
SECRET_KEY=bench-secret-key \
ADMIN_KEY=bench-admin-key \
SEND_OTP_FLAG=no \
DOMAIN=127.0.0.1 \
PORT=18080 \
go run .
```

In a second terminal, run the stress harness against it:

```bash
# Quick verification across all scenarios (health, profile, join, quiz detail, ws-answers, mixed)
go run ./cmd/loadtest -target http://127.0.0.1:18080 -mode all -concurrency 128 -duration 5s -ws-students 100 -ws-answers 20

# Heavy single-node stress test (256 HTTP workers + 500 concurrent WS students x 50 answers = 25,000 WS msgs)
ulimit -n 65535
go run ./cmd/loadtest -target http://127.0.0.1:18080 -mode all -concurrency 256 -duration 10s -ws-students 500 -ws-answers 50
```

Available `-mode` options: `all`, `health`, `profile`, `quiz-detail`, `join`, `ws-answers`, `mixed`.

---

## 2. Bottlenecks Identified & Eliminated

1. **Per-Request Auth DB + Preload Overhead (`utils/util.go`, `utils/cache.go`):**
   - *Before:* Every authenticated request executed HMAC verification + `os.Getenv` + 3 SQL queries (`users` + `.Preload("UserDetails")` + `.Preload("QuizEvents")` + `.Preload("EventResults")`).
   - *After:* Added a **64-shard RWMutex token + user cache** (30s TTL with immediate epoch-based `InvalidateUserCache` on password/profile/user mutations), atomic `SECRET_KEY` env caching, and dropped unused `QuizEvents`/`EventResults` preloads on auth checks.
2. **Repeated Disk Reads & JSON Re-Sanitization (`models/models.go`, `utils/cache.go`, `api/teacher.go`, `api/student.go`, `sockets/handler.go`):**
   - *Before:* `GET /quiz/{id}`, `POST /quiz/join`, and `/ws` connect queried the DB, read the quiz JSON from disk, and re-marshaled `SanitizeQuizForStudent` on every request.
   - *After:* Added in-memory quiz file byte caching and a **64-shard quiz detail cache** holding pre-encoded `json.RawMessage` payloads (both raw host and sanitized student JSON) with immediate `InvalidateQuizCache` on quiz edits, settings changes, and start/pause/resume/extend/end transitions.
3. **Synchronous SQLite Persist on Every WebSocket Answer (`sockets/handler.go`):**
   - *Before:* Every incoming WS `answer` triggered synchronous `PersistRoomState` SQLite `UPDATE` + `UPDATE` contention, starving all concurrent HTTP readers and capping WS answers at ~2.2k/sec.
   - *After:* Upgraded `SessionStore` to **64 shards (`RecordAnswerAndList` O(Q) per user)** and moved answer/join room snapshots to **debounced async batching** (`500ms`, configurable via `ROOM_PERSIST_INTERVAL_MS`) while keeping critical lifecycle transitions (`start`/`pause`/`resume`/`extend`/`kick`/`submit`/`Reset`) synchronous and crash-safe.
4. **Blocking Per-Client Broadcast Encoding & SQL in `pushStudentsUpdate` (`socManager/manager.go`, `sockets/handler.go`):**
   - *Before:* Broadcasts JSON-marshaled per recipient with blocking socket writes, and `pushStudentsUpdate` queried SQLite (`Preload("UserDetails").Where("id IN ?")`) on every connect/disconnect.
   - *After:* Added per-client buffered **async write pumps** (`StartWritePump`), pre-encoded broadcasts once via `websocket.NewPreparedMessage`, tracked student metadata directly on `Client` (zero SQL queries), and coalesced large-room `students_update` pushes (`100ms` when `> 10` clients).
5. **Router, DB PRAGMAs, CORS & Logging Contention (`main.go`, `db/db.go`):**
   - *Before:* `gorilla/mux`, per-request `CORS_ALLOWED_ORIGINS` `os.Getenv` + `strings.Split`, verbose info logging on stderr mutex, and default GORM/SQLite settings.
   - *After:* Switched to Go 1.22+ `http.ServeMux`, pre-parsed CORS origin sets, pre-encoded `/health` JSON, GORM `SkipDefaultTransaction: true` + `PrepareStmt: true` + error-level logging, SQLite WAL + `synchronous=NORMAL` + `temp_store=MEMORY` + `64MB` cache PRAGMAs, MySQL pool tuning (`DB_MAX_OPEN_CONNS=200`, `DB_MAX_IDLE_CONNS=100`), and `VERBOSE_LOGS=true` opt-in for hot-path debug logs.

---

## 3. Measured Benchmarks (Before vs After)

Measured locally on Linux `amd64` (`12` logical CPUs, `14 GiB` RAM, loopback `127.0.0.1`, `DB_DRIVER=sqlite`).

### A. Apples-to-Apples Comparison (`-concurrency 128 -duration 5s -ws-students 100 -ws-answers 20`)

| Scenario | Before RPS / msg/s | After RPS / msg/s | Speedup | Latency p50 -> p50 | Latency p99 -> p99 | Errors |
|---|---:|---:|---:|---:|---:|---:|
| `GET /health` | 95,989.0 req/s | **106,382.3 req/s** | 1.1x | 0.902ms -> **0.842ms** | 5.957ms -> **5.310ms** | 0 |
| `GET /user/profile` (auth) | 2,810.3 req/s | **83,406.5 req/s** | **29.7x** | 41.784ms -> **1.097ms** | 113.985ms -> **6.466ms** | 0 |
| `POST /quiz/join` (100 concurrent) | 1,135.0 req/s | **6,065.2 req/s** | **5.3x** | 44.002ms -> **6.624ms** | 82.176ms -> **15.855ms** | 0 |
| `GET /quiz/1` (auth student) | 2,203.5 req/s | **66,759.6 req/s** | **30.3x** | 53.974ms -> **1.337ms** | 133.301ms -> **8.396ms** | 0 |
| `WS Live Answers` (100 x 20 = 2,000) | 2,194.0 msg/s | **130,277.5 msg/s** | **59.4x** | 471.518ms -> **7.765ms** | 902.647ms -> **14.721ms** | 0 (100/100 graded) |
| `Mixed HTTP + 100 live WS` | 421.1 HTTP req/s (1,791.8 ack/s) | **67,122.4 HTTP req/s** (6,350.6 ack/s) | **159.4x** (HTTP) | 262.020ms -> **1.284ms** | 683.258ms -> **8.755ms** | 0 |

### B. Sustained High-Scale Stress Run (`-concurrency 256 -duration 10s -ws-students 500 -ws-answers 50`)

| Scenario | Total Completed | Sustained Throughput | p50 Latency | p95 Latency | p99 Latency | Errors |
|---|---:|---:|---:|---:|---:|---:|
| `GET /health` | 1,066,478 | **106,634.3 req/s** | 1.517ms | 7.456ms | 11.159ms | **0** |
| `GET /user/profile` (auth) | 860,635 | **86,052.7 req/s** | 1.808ms | 9.402ms | 14.488ms | **0** |
| `POST /quiz/join` (500 concurrent) | 500 (92ms) | **5,444.5 req/s** | 9.766ms | 26.131ms | 35.001ms | **0** |
| `GET /quiz/1` (auth student) | 684,561 | **68,432.1 req/s** | 2.183ms | 12.361ms | 19.110ms | **0** |
| `WS Live Answers` (500 x 50 = 25,000) | 25,000 (209ms) | **119,340.5 msg/s** | 103.627ms | 166.656ms | 193.816ms | **0** (`500/500` graded) |
| `Mixed HTTP + 100 live WS` | 675,524 HTTP + 62,283 WS acks | **67,530.0 HTTP req/s** + 6,228.3 ack/s | 2.160ms | 12.600ms | 19.987ms | **0** |

---

## 4. Production Blueprint for Sustained 100,000+ RPS Across All Endpoints

While a single optimized instance already achieves **106k+ RPS** on `/health`, **86k RPS** on authenticated profile reads, and **119k–130k msg/s** on live WebSocket answers, sustaining **100k+ RPS** across real production traffic requires matching the deployment topology to the workload:

1. **Separate CPU-Bound Auth from Hot Exam Traffic:**
   - `POST /register` and `POST /login` run `bcrypt.DefaultCost` (~50–100ms CPU per core, intentionally slow for password security -> ~120–240 logins/s per 12-core node).
   - **Production rule:** Issue JWTs ahead of exam start or distribute login bursts across auto-scaled auth replicas behind edge rate-limiting.
2. **Use MySQL Primary + Read Replicas (`DB_DRIVER=mysql`) Instead of SQLite:**
   - SQLite serializes writes on a single connection. For concurrent heavy writes (quiz end bulk `EventResult` inserts, audit logs, question bank CRUD), configure `DB_DRIVER=mysql` with `DB_MAX_OPEN_CONNS=200`, `DB_MAX_IDLE_CONNS=100`, and route heavy analytics/results reads (`GET /quiz/{id}/results`) to MySQL read replicas or cached snapshots.
3. **Host OS & Reverse Proxy Kernel Tuning (Linux):**
   - Raise file descriptor limits (`LimitNOFILE=1048576` in systemd / `ulimit -n 1048576` — default Ubuntu/Fedora `1024` caps total open sockets).
   - Tune TCP & ephemeral ports in `/etc/sysctl.conf`:
     - `net.core.somaxconn = 65535`
     - `net.ipv4.tcp_max_syn_backlog = 65535`
     - `net.ipv4.ip_local_port_range = 1024 65535`
     - `net.ipv4.tcp_tw_reuse = 1`
4. **Horizontal Scaling Strategy (N Stateless + Sticky Room Nodes):**
   - **HTTP Reads:** Place 3–4 Go backend nodes behind Nginx/HAProxy/Envoy (`keepalive` upstream connections) to clear **200k–300k RPS** across cached authenticated endpoints. Subscribe to a lightweight Redis Pub/Sub invalidation channel on `InvalidateUserCache` / `InvalidateQuizCache` if instant cross-node cache busting (<30s TTL) is required.
   - **WebSocket Quiz Rooms:** Either:
     - Route `/ws` and `/quiz/{id}/...` with consistent-hash affinity on `channel_code` so each live quiz room stays local in RAM on one shard node (supporting tens of thousands of students per node), OR
     - Externalize `SessionStore` (Redis Hashes) + `socManager` room fan-out (Redis Pub/Sub) with async worker batch inserts into MySQL for fully stateless WS nodes.
5. **Tuning Environment Variables:**
   - `DB_DRIVER=mysql`, `DB_MAX_OPEN_CONNS=200`, `DB_MAX_IDLE_CONNS=100`, `DB_LOG_LEVEL=error`
   - `ROOM_PERSIST_INTERVAL_MS=500` (adaptive `>= 5s` for mega-rooms `> 1,000` participants; set `ROOM_PERSIST_ENABLED=false` when offloading checkpoints to Redis)
   - `VERBOSE_LOGS=false` (default; set `true` only when debugging per-frame WS activity)

---

## 5. Mega-Scale Benchmarks & Fleet Sizing: 10,000 Simultaneous Quizzes × 5,000–10,000 Participants (50M–100M Users)

Running **10,000 simultaneous quizzes × 5,000–10,000 participants = 50,000,000 to 100,000,000 concurrent connections**. While TCP socket and RAM physics prevent any single OS kernel from holding 50M–100M WebSockets on one machine, both core scaling axes (**10k active rooms** and **10k participants in one room**) were hardened and stress-tested directly on this codebase, alongside a **2,020 concurrent live TCP WebSocket** multi-room benchmark to measure real per-socket memory overhead.

### A. Mega-Scale Hardening Applied (`socManager`, `utils`, `sockets`, `api/teacher.go`)

1. **64-Shard `socManager.Manager` & 4,096-Stripe `SessionStore`:** Eliminated the single global room-registry mutex and session-map mutex across 10,000 concurrent rooms (`64` room shards × `64` user shards = `4,096` independent lock stripes).
2. **Mega-Room Host Throttling & Bounded `students_update`:** Added atomic `HasConnectedHosts()`, lock-free `AllowHostFeedUpdate(50)` (`50 updates/s` cap when `> 500` students connected), zero-work skip when no host is listening, and capped `students_update` payloads (`<= 500` entries + exact `connected_count` / `submitted_count` / `violation_count`).
3. **Bounded `end_quiz_event` WS Broadcast:** Capped live WS finalization broadcasts at the **Top 50** summary entries (`ExtraInfoJson` stripped) + `total_participants` count, preventing multi-hundred-gigabyte broadcast amplification across 10,000 participants.
4. **Parallel Grading & Batched `ON CONFLICT` Upsert (`FinalizeQuiz`):** Replaced `20,000` serial SQL queries per 10k-participant room with `GOMAXPROCS` parallel grading workers followed by `CreateInBatches(..., 500)` upserts inside one DB transaction.
5. **Pre-Aggregated Results Cache & Paginated `GET /quiz/{id}/results`:** Added 64-shard `quizResultsCache` (`30s` TTL) storing pre-aggregated `question_stats`, compact summary leaderboard, and `RawExtraByUser` bytes for O(1) lazy single-user review decoding + `?limit=&offset=` pagination (`200` default page size, preserving caller rank visibility).
6. **Memory-Lean WebSockets & Lock-Free Persist Trigger:** Reduced pooled WS buffers (`1 KB`) and per-student send queue (`64`), added `Room.Dirty` atomic deduplication + `5s` adaptive persistence cadence for rooms `> 1,000` clients (`ROOM_PERSIST_ENABLED=false` toggle).

### B. Measured Mega-Scale Test & Live Benchmark Output

| Verification | Workload | Measured Result | Memory / DB Metric | Errors |
|---|---|---|---|---:|
| `TestScale10kSimultaneousRooms` (`-race`) | `10,000` rooms created (`16` workers) + `200,000` answers (`64` workers) | Rooms in **15ms**; Writes in **133ms** (**1,504,809 writes/s**) | Live `HeapAlloc` delta: **63.13 MB** | **0** |
| `TestScaleMegaRoom10kParticipantsFinalizeAndResults` (`-race`) | `10,000` students × `10` Qs (`100,000` answers) finalize + `1,280` `/results` reads (`64` workers) | Recorded in **32ms**; Finalized in **13.426s** (`-race`); Results storm **1,101.9 req/s** | `10,000` `event_results` persisted; WS broadcast capped at `50` | **0** |
| Live Multi-Room WS (`-mode multi-room -rooms 20 -ws-students 100 -ws-answers 20`) | `20` simultaneous rooms × `100` student WSs + `20` host WSs (`2,020` live TCP sockets), `40,000` answers | **40,000** `answer_ack`s in **307ms** (**130,204.9 msg/s**, `p50=139.7ms`, `p99=275.5ms`) | Idle RSS: **21.1 MB** (`21096 kB`); Post-burst RSS: **80.8 MB** (`80832 kB`, ~**29.6 KB/socket** settled); Peak `VmHWM`: **226.6 MB** (`226552 kB`) | **0** |
| Post-Quiz Thundering Herd (`-mode results-storm -ws-students 500 -concurrency 256`) | `500` finalized participants hammered by `256` HTTP workers for `5s` | **49,190 reqs** -> **9,786.3 req/s** (`p50=7.157ms`, `p99=239.128ms`) | Served directly from `quizResultsCache` | **0** |
| 256-Concurrency Regression Check (`-mode all -ws-students 200 -ws-answers 25`) | Full suite regression check | `/health`: **106,818.8 req/s**, `/user/profile`: **86,806.5 req/s**, `/quiz/join`: **5,956.9 req/s**, `/quiz/{id}`: **70,026.3 req/s**, `WS`: **145,882.9 msg/s**, `Mixed`: **68,520.9 req/s** | `200/200` graded | **0** |

### C. Distributed Fleet Architecture for 50M–100M Concurrent Users

To run **10,000 rooms × 5,000–10,000 students = 50M–100M concurrent participants** in production:

| Tier | Bottleneck / Requirement | Target Sizing for 100M Concurrent Users |
|---|---|---|
| **Edge / L4 Load Balancer** | 100M long-lived TCP connections exceed any single kernel FD/port table | Anycast BGP + ECMP L4 load balancers (Maglev/DPDK/NLB) hashing on `channel_code` so each room is pinned to a Gateway node |
| **WebSocket Gateway Tier** | Settled ~`30 KB/conn` Go memory + ~`32–64 KB/conn` kernel socket buffers (~`80–150 KB/conn` peak safe budget); Gorilla WS ~`200k` sockets per `64 GB` node | **~500 Gateway nodes** (`200k` WS/node = `20` rooms × `10k` students each; **~250 nodes** for `50M` users). Even if all 100M users answer once every 10s (`10M msg/s` cluster-wide), each gateway handles ~`20k msg/s` — under 16% of the measured **130k–145k msg/s** single-node ceiling. Switching to event-driven `epoll`/`gobwas/ws` cuts idle RAM ~3× (~`150–250` nodes). |
| **Auth / Lobby Join Tier** | `POST /login` (`bcrypt` CPU) + `POST /quiz/join` burst | Pre-issue JWTs before exam start and stagger room entry over `5–15 min` (`100M / 600s ≈ 167k joins/s` -> ~`30–40` stateless join/auth API nodes). |
| **Ephemeral Checkpoint Tier** | `10,000` rooms × `10k` answers = multi-MB blobs if written to SQLite/MySQL | Set `ROOM_PERSIST_ENABLED=false` on Gateways and stream per-answer checkpoints incrementally into a **64–128 shard Redis Cluster** (`HSET`). |
| **Async Grading & Sharded DB** | Simultaneous end-of-quiz writes (`100M` `EventResult` inserts) | Emit `quiz.finalize` jobs onto **Kafka / NATS JetStream** consumed by stateless grading workers writing batched `ON CONFLICT` inserts into **sharded MySQL / Vitess / TiDB** partitioned by `quiz_event_id`. Serve CDN-cached top-200 leaderboard pages alongside paginated API `/quiz/{id}/results?limit=200`. |
