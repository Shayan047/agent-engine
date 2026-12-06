# LEARNING.md

## Where we are
- Stage: 1 — Event log + replay
- Last chunk: 1.1 Connect to Postgres (`internal/db → Connect`)
- Next chunk: 1.2 Schema + migrate (`runs` and `events` tables)

## Topics we covered
### Setup
- **docker compose healthcheck** — compose runs `pg_isready` every 2s so we know when Postgres really accepts connections, not just when the container started — `docker-compose.yml`
- **named volume** — Postgres data lives in a Docker volume, outside the container. `stop` pauses the container; `down` deletes the container but keeps the volume; `down -v` deletes the volume too = all data gone — `docker-compose.yml`
- **`internal/` folder** — Go rule: packages under `internal/` can only be imported by code in this module — `internal/`
- **`cmd/<name>/`** — Go convention: each folder under `cmd/` is one runnable program (`package main`) — `cmd/engine/main.go`

### Stage 1 — Event log + replay
- **Connection pool** — a set of reusable DB connections. Opening one is slow (network + login + a new Postgres process), so we reuse them; the pool also caps how many are open. `pool.QueryRow` borrows and returns one for you — `internal/db → Connect`
- **Lazy pool** — `pgxpool.New` starts with ZERO connections; it only stores the address. The first real connection opens when someone needs one — `internal/db → Connect`
- **Ping** — a tiny "are you there?" to Postgres; the first real contact. We ping at startup so a dead DB fails in second 1 — `internal/db → Connect`
- **Not saved = didn't happen** — if a step's result never reached Postgres, the engine treats the step as not done and re-runs it on replay. Safe for an LLM call (costs money), dangerous for Stripe (double refund → stage 2)
- **Go errors** — no exceptions: functions return `(value, error)`, checked with `if err != nil`. `fmt.Errorf("...: %w", err)` wraps an error (like `raise X from err`)
- **`context.Context`** — first argument that carries a deadline/cancel; e.g. 5s timeout so a ping can't hang forever — `internal/db/db_test.go`
- **`go test -count=1`** — forces tests to really run instead of showing a cached result

## Why we chose this
- **pgx instead of `database/sql` + `lib/pq`** — lib/pq is in maintenance mode; pgx is the actively maintained, Postgres-specific driver with a built-in pool. With lib/pq we'd get fewer fixes and no native pool.
- **Ping at startup instead of finding out on the first query** — a dead DB should stop the engine immediately. Without the ping, the engine looks healthy, calls the LLM, then crashes on the save: wasted call, confusing error far from the cause.
- **Docker Postgres for tests instead of mocks** — the engine's correctness depends on real Postgres behavior (transactions, constraints); a mock would hide exactly the bugs we care about.

## Code to know
- `internal/db/db.go → Connect` — makes the (empty) pool, pings to prove Postgres is reachable, closes the pool and returns an error if not.

## Weak spots
- (2026-12-06) **Pool vs ping** — creating a pool does not connect; only the ping (or first query) does. Why ping at startup.
- (2026-12-06) **DB down mid-run** — the unsaved step is not lost forever: not saved = didn't happen, replay re-runs it. Dangerous only for side effects (Stripe).
- (2026-12-06) **`down` vs `down -v`** — `-v` deletes the volume = all data.

## Interview lines
- **"What happens if the DB dies mid-run?"** — Anything not committed to Postgres is treated as not done; on recovery, replay re-runs that step. That's safe for pure steps, and for side effects like payments we add idempotency keys.
