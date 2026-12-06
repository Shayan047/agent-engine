# LEARNING.md

## Where we are
- Stage: 1 — Event log + replay
- Last chunk: 1.2 Schema + migrate (`runs`, `events`, `schema_migrations`)
- Next chunk: 1.3 AppendEvent + LoadHistory (1.4 was merged into it; stage 1 now has 8 chunks)

## Topics we covered
### Big picture
- **What we're building** — infrastructure, not a web app: an engine that runs LLM agents' multi-step runs (minutes to days) and saves each finished step to Postgres, so after a crash it continues from the last saved step and never repeats a side effect (no double Stripe refund)
- **Who does what** — agent code (Python, later) = *what* to do; Go engine = runs steps *safely* and replays after crashes; Postgres = the notebook of finished steps. Recipe / cook / notebook
- **vs normal backend** — a web request is short; if it crashes the user retries. An agent run is long with side effects, so "just retry everything" would double-refund
- **How a run happens** — a caller (e.g. a shop's backend, not a browser) asks the engine "start refund agent for order 123"; the engine saves a `runs` row and replies at once with a run id (like a parcel tracking number), the work happens in the background. A **worker** (process running the agent code) checks Postgres before each step: done → reuse saved answer; not done → run it and save. After a crash another worker re-runs from the top, skipping saved steps
- **We don't build an LLM** — the LLM is an external API (Claude/OpenAI), like Stripe; to the engine an LLM call is just a step whose result gets saved. Stage 1 uses a fake LLM that always says "approved"
- **Why LLM agents especially need this** — LLM calls are slow + cost money (don't repeat after a crash) and can answer differently each time, so replay must reuse the saved answer (asking again could say "deny" after Stripe already refunded)
- **Flow** — Python agent → gRPC (stage 8) → Go engine → Postgres. In stage 1 the refund agent is a Go function with fake tools. Real-world equivalent: Temporal

### Setup
- **docker compose healthcheck** — compose runs `pg_isready` every 2s so we know when Postgres really accepts connections, not just when the container started — `docker-compose.yml`
- **Container vs volume** — container = the running Postgres program, disposable (laptop); volume = Docker-managed storage plugged into it where the data lives (external drive). Replace the container, keep the volume → data survives
- **named volume** — Postgres data lives in a Docker volume, outside the container. `stop` pauses the container; `down` deletes the container but keeps the volume; `down -v` deletes the volume too = all data gone — `docker-compose.yml`
- **`internal/` folder** — Go rule: packages under `internal/` can only be imported by code in this module — `internal/`
- **`cmd/<name>/`** — Go convention: each folder under `cmd/` is one runnable program (`package main`) — `cmd/engine/main.go`

### Stage 1 — Event log + replay
- **Connection pool** — a set of reusable DB connections. Opening one is slow (network + login + a new Postgres process), so we reuse them; the pool also caps how many are open. `pool.QueryRow` borrows and returns one for you — `internal/db → Connect`
- **Lazy pool** — `pgxpool.New` starts with ZERO connections; it only stores the address. The first real connection opens when someone needs one — `internal/db → Connect`
- **Ping** — a tiny "are you there?" from our Go program to the Postgres program in our container (localhost:5432); the first real contact. We ping at startup so a dead DB fails in second 1 — `internal/db → Connect`
- **Why a lazy pool still helps** — a connection is opened once and then KEPT after use (the waiter isn't fired). Cost is paid once per connection, not once per query; a 2nd connection opens only when two queries run at the same time. After a successful ping the pool holds 1 open connection — `internal/db → Connect`
- **Not saved = didn't happen** — if a step's result never reached Postgres, the engine treats the step as not done and re-runs it on replay. Safe for an LLM call (costs money), dangerous for Stripe (double refund → stage 2)
- **Go errors** — no exceptions: functions return `(value, error)`, checked with `if err != nil`. `fmt.Errorf("...: %w", err)` wraps an error (like `raise X from err`)
- **`context.Context`** — first argument that carries a deadline/cancel; e.g. 5s timeout so a ping can't hang forever — `internal/db/db_test.go`
- **`go test -count=1`** — forces tests to really run instead of showing a cached result
- **`runs` and `events` tables** — `runs` = one row per agent run (agent, input, status); `events` = one row per thing that happened, numbered `seq` 1, 2, 3… per run, with a JSONB `payload` (step result) — `internal/db/migrations/001_init.sql`
- **Append-only** — events are only INSERTed, never updated/deleted; the history is the truth replay reads — `001_init.sql`
- **Composite primary key `(run_id, seq)`** — the pair must be unique: the DB refuses a second "step 3" for the same run — `001_init.sql`
- **Migrations** — like Alembic: each SQL file runs once, and which ones ran is recorded in a `schema_migrations` table inside the same DB, so restarts skip them and a fresh DB gets everything — `internal/db → Migrate`
- **`//go:embed`** — copies files (our SQL) into the compiled program; can only reach files in the same folder or below — `internal/db/migrate.go`
- **Transaction** — all or nothing: every change lands at `Commit`, or none do. Uncommitted changes are invisible to other connections — `internal/db → applyOne`
- **How Postgres knows we crashed** — our process dies → the OS closes its connection → Postgres sees an open transaction with no commit and discards it. Power/network loss: no hang-up, Postgres notices later via keepalive checks (can take minutes)
- **Two engines migrate at once** — both CREATE TABLE in their own tx; Postgres makes the 2nd wait, then it fails ("already exists") and rolls back. Tables exist once, DB clean; the slower engine exits at startup and works on restart
- **Our transaction can't undo the outside world** — a DB rollback undoes our rows, not Stripe's refund. Side effects outside Postgres need a different fix (stage 2)

## Why we chose this
- **pgx instead of `database/sql` + `lib/pq`** — lib/pq is in maintenance mode; pgx is the actively maintained, Postgres-specific driver with a built-in pool. With lib/pq we'd get fewer fixes and no native pool.
- **Ping at startup instead of finding out on the first query** — a dead DB should stop the engine immediately. Without the ping, the engine looks healthy, calls the LLM, then crashes on the save: wasted call, confusing error far from the cause.
- **Append-only event rows instead of one `current_step` column we update** — replay needs each finished step's saved result (LLM's "approve", Stripe refund id), not just "we're at step 3". With an updated column, after a crash there are no saved answers to replay with, and no history to debug.
- **Run a migration + record it in ONE transaction instead of two separate writes** — crash between them → tables exist but "001 done" missing → every restart re-runs 001 → "table already exists" → engine stuck forever.
- **Record applied migrations in a DB table instead of a file** — the record must describe the DB it lives in; a fresh DB has an empty record, so everything runs.
- **Docker Postgres for tests instead of mocks** — the engine's correctness depends on real Postgres behavior (transactions, constraints); a mock would hide exactly the bugs we care about.

## Code to know
- `internal/db/db.go → Connect` — makes the (empty) pool, pings to prove Postgres is reachable, closes the pool and returns an error if not.
- `internal/db/migrate.go → applyOne` — runs one SQL file and writes "done" in the same transaction: both happen or neither.

## Weak spots
- (2026-12-06) **Pool vs ping** — creating a pool does not connect; only the ping (or first query) does. Why ping at startup.
- (2026-12-06) **DB down mid-run** — the unsaved step is not lost forever: not saved = didn't happen, replay re-runs it. Dangerous only for side effects (Stripe). — ✅ answered correctly 2026-12-06 (1/2)
- (2026-12-06) **`down` vs `down -v`** — `-v` deletes the volume = all data.

## Interview lines
- **"What is this project?"** — A durable execution engine for LLM agents: it records every completed step in Postgres, so a crashed run resumes from its last step instead of starting over, and tool calls like payments never run twice. Like a small Temporal, built from scratch in Go.
- **"What happens if the DB dies mid-run?"** — Anything not committed to Postgres is treated as not done; on recovery, replay re-runs that step. That's safe for pure steps, and for side effects like payments we add idempotency keys.
- **"What is a transaction?"** — A group of writes that is all-or-nothing: they all become visible at commit, or none do; if the client crashes before commit, Postgres discards them. It can't undo side effects outside the database, like a payment.
