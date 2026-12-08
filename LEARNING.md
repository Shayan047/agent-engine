# LEARNING.md

## Where we are
- Stage: 2 — Safe tool calls (idempotency keys, outbox); plan proposed 2026-12-07, waiting for OK + "go" on 2.1 (explanation already given 12-07: reread it first)
- Last chunk: 1.8 worker loop (stage 1 done)
- Next: 2.1 idempotent StartRun (UNIQUE idempotency_key on runs; same key → existing run). Plan: 2.2 step keys · 2.3 fake Stripe honoring keys · 2.4 refund agent sends the key · 2.5 chaos test v1 · 2.6 outbox write · 2.7 outbox sender · 2.8 chaos test v2

## Stage recaps
**Stage 1 — Event log + replay (done 2026-12-07)**
1. Postgres holds every run (`runs`) and an append-only diary of finished steps (`events`, unique `(run_id, seq)`).
2. `Step` replays by position: saved → return the saved result without redoing work; not saved → do it, then save. Name check stops changed code (`ErrNonDeterminism`).
3. `Execute` finishes runs: completed / failed (permanent) / left running (temporary, retried); final event + status in one transaction.
4. A polling worker finds unfinished runs by itself and resumes them after a real crash (Ctrl+C rehearsal).
5. Known gaps: crash between a side effect and its save repeats it (stage 2), duplicate starts (stage 2), only one worker allowed (stage 3).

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
- **Event** — a record of something that ALREADY happened in a run, written after it finished (past tense: RunStarted, StepCompleted, RunCompleted). Not a request, not work in progress. A run's events = its diary; replay reads it from the top — `internal/store → AppendEvent / LoadHistory`
- **Worker** — just a running copy of a program that runs agent code. Engine started 3 times = 3 workers. Loop: find unfinished run → run next steps → save an event after each. More workers = speed + survival; danger = two grab the same run (stage 3)
- **Optimistic concurrency** — no lock up front; the writer says "I'm writing #3", the `(run_id, seq)` key lets exactly one #3 win, the rest get `ErrConflict`. Google Docs (detect clash on save) vs library book (pessimistic lock) — `internal/store → AppendEvent`
- **What ErrConflict means** — "this position is already recorded, by someone else, with THEIR result" (which may differ: their LLM said approve, yours deny). Your view of the history is stale (they may be at #5 already) → stop, reload, use the winner's version. It does NOT undo your side effect
- **Goroutine** — a lightweight function running at the same time as the rest of the program (`go f()`). Test fakes 10 workers as 10 goroutines; the pool opens extra connections, so Postgres sees 10 separate writers — `internal/store/events_test.go`
- **Flaky test** — a test whose result depends on timing/luck. We ran the race test 20× (200 racers): always 1 winner, 9 refused → the rule doesn't depend on who's fastest
- **Single write vs pair** — one INSERT is already all-or-nothing on its own; a transaction only matters when 2+ writes must stick together
- **`DBTX` interface** — "anything with `Exec`": the pool and a transaction both fit automatically. `AppendEvent(ctx, conn DBTX, ...)` just calls `conn.Exec`; whatever was passed in runs its own Exec (pool → saved now; tx → saved at Commit). No `if` inside — `internal/store/events.go → DBTX`
- **The caller decides** — the code calling `AppendEvent` picks what goes in the `conn` slot: StartRun has a pair of writes → passes `tx`; a single step save → passes `pool`. Whoever opens the transaction also commits it — `internal/store/runs.go → StartRun`
- **Pool vs transaction** — pool: made once by `pgxpool.New`, many connections, lives until the engine stops. Transaction: made by `pool.Begin()`, borrows ONE connection, holds it until Commit/Rollback, then returns it (one waiter assigned to your table for the meal)
- **StartRun** — run row + event #1 "RunStarted" in one transaction, returns the run id (tracking number). Crash before Commit → neither exists — `internal/store → StartRun`
- **Lost reply → duplicate run** — StartRun commits run 42 but the reply is lost; the shop retries and gets run 43 for the SAME order → two refund runs. Nothing in our DB links "order 123" to run 42 yet. Fix: idempotency key (stage 2 idea, applied to starting runs)
- **Idempotency key** — unique per INTENDED ACTION, not per attempt: the shop makes the key once ("refund order 123") and sends the SAME key on every retry. A UNIQUE column on runs makes the retry clash, and the engine returns the existing run 42 instead of creating 43. Stripe uses the same idea (Idempotency-Key header)
- **`defer tx.Rollback` after a Commit** — Rollback on an already-committed tx does nothing (pgx knows it's closed). So: success → Commit, then the deferred Rollback is a no-op; early return → the deferred Rollback really rolls back and frees the connection
- **Leaked transaction** — a bug returns without Commit/Rollback: the process is alive, so the connection is NOT cut and Postgres frees nothing. Each leak holds a connection forever; after 8 the pool is empty and the engine freezes without crashing. `defer tx.Rollback` guarantees the connection always comes back
- **Step + replay** — agent code always re-runs from the top; `Step(run, "name", work)` checks the diary by POSITION (Nth Step call ↔ Nth saved step): saved → return saved result, `work` not called; not saved → run `work`, save result as event lastSeq+1. Failed work is not saved → retried next execution — `internal/engine → Step`
- **Resume** — every execution loads the diary from Postgres first, never from memory; that's why a different process can pick the run up — `internal/engine → Resume`
- **Process vs thread vs goroutine** — process = a running program with its own memory (each `go run` = new process = new worker in the demo); thread = runs inside a process, shares its memory; goroutine = Go's even lighter version, many per thread. Durability only needs: the new worker shares NOTHING with the old one except Postgres
- **PID (process id)** — real number the OS gives each running program at start (`os.Getpid()`); unique among running processes, reused later. Different PIDs in the demo prove different processes
- **Recipe vs diary** — WHAT to do = agent code written by a developer (the recipe, same for every run of that agent); the diary only says what's DONE. Zero step events = fresh run → every Step runs live. Which code to run comes from `runs.agent` ("refund"); demo calls refundAgent directly, later a lookup table "refund" → function
- **Existence = done** — there is no "done" column: a StepCompleted event is written only AFTER the work finished, so a row existing means done, no row means not done. `type` filters step events, `seq` orders them
- **Ambiguous failure (timeout)** — "Stripe said no" is a clear answer; a timeout means we DON'T KNOW if it happened. Step saves nothing on error, so the next execution retries → possible 2nd refund. Fix: idempotency key sent to Stripe (stage 2)
- **Demo CLI** — `go run ./cmd/demo start` / `run <id> --crash-after refund` / `run <id>`: each command is a separate process (= separate worker); watch `runs`/`events` in DBeaver (db/user/pass: engine) — `cmd/demo/main.go`
- **Non-determinism** — replay only works if the agent code, given the same saved answers, makes the SAME Step calls in the SAME order. Broken by: deploying changed code mid-run, or branching on things that change between executions (current time, random numbers, Go map order)
- **Name check** — position picks WHICH saved step; the saved `name` must equal the name the code asks for, else `ErrNonDeterminism` before `work` can run, nothing saved, run stops. Diary stays untouched, so old code can still finish it — `internal/engine → Step`
- **Deploy mid-run** — runs last hours/days, so a run started by OLD code can be resumed by a worker with NEW code. Demo fakes it: `run <id> --with-fraud-check` = "new version" with an extra step — `cmd/demo/main.go`
- **Read changing values inside a Step** — `hour := Step("read_clock", now)`: the first execution saves 11, replay returns 11 → same branch every time
- **Execute / FinishRun** — the agent never finishes the run itself; it just returns. `Execute` looks at what it returned: nil → FinishRun "completed"; ErrNonDeterminism → FinishRun "failed"; other error → nothing (stays running, retried later). FinishRun = a NEW final event (#5 RunCompleted) + status update in ONE transaction. The last step's own event (#4 email) was saved earlier by Step, alone; a crash between them leaves #4 saved, no #5, status running → next Execute replays and finishes — `internal/engine → Execute`, `internal/store → FinishRun`
- **Conditional update (compare-and-set)** — `UPDATE runs SET status='completed' WHERE id=1 AND status='running'`. The condition sits in the WHERE, so once the run is completed the row no longer matches → 0 rows changed (a plain `WHERE id=1` would match again and report 1 row). Even if two workers update at the same instant, Postgres makes the 2nd wait, then re-checks the WHERE on the new value → 0 rows. Always check RowsAffected: an UPDATE that changes nothing is NOT an error — `internal/store → FinishRun`
- **Worker loop (polling)** — every pass: `ListRunning` (status = 'running') → look up each run's recipe in the Registry → Execute → wait 1s or stop. Keeps NOTHING in memory between passes, so a fresh worker after a crash knows exactly what to do. New runs picked up next pass; finished ones drop out; temporary failures retried next pass — `internal/engine → RunWorker`
- **Registry** — map from agent name to agent code (`"refund"` → refund agent), like a Python dict of functions; recipes are compiled into the worker, `runs.agent` says which one — `internal/engine → Registry`, `cmd/engine/main.go`
- **The worker program** — `go run ./cmd/engine` = the worker (2s fake steps); `go run ./cmd/demo start` = the shop. Ctrl+C on the worker = a real crash; restart → it finds the half-done run and replays. 🔴 shows for the first step not in the diary and all after it — regardless of the real world
- **Polling vs notifications** — a notification sent while the worker is down is lost → the run waits forever. Polling re-asks Postgres, so a restarted worker finds everything it missed. Storing notifications in a table just means polling that table instead. Real systems: notification as a fast "wake up" hint + polling as the safety net
- **One worker = sequential** — runs handled one after another; 10,000 runs × 6s ≈ 16.7 hours for the last. More workers would help, but today they'd all grab the same runs (all see run 1 first) → every run executed many times → stage 3 leases
- **`select` on channels** — wait for whichever comes first: `ctx.Done()` (told to stop) or `time.After` (timer) — `internal/engine → RunWorker`
- **At-least-once vs at-most-once** — do work THEN save (ours): a crash in between repeats the work (double refund) = at-least-once. Save THEN do work: a crash in between skips it forever (refund never happens) = at-most-once. Neither is exactly-once; stage 2 makes at-least-once safe with idempotency keys (the repeat becomes harmless), which at-most-once can never fix
- **Go map order is random** — looping over a map gives a different order each execution → replay hands saved results to the wrong customers, and the name check can't see it (all names are `send_email`). Loop over a sorted list, or read the list inside a Step
- **Our transaction can't undo the outside world** — a DB rollback undoes our rows, not Stripe's refund. Side effects outside Postgres need a different fix (stage 2)

### Stage 2 — Safe tool calls
- **Race (check-then-act)** — "SELECT: any run with this key? → none → INSERT" is two separate trips to Postgres; a second request's check can land in the gap and also see none → two runs (42, 43) for one order. The gap lasts until COMMIT (uncommitted rows are invisible), and retries arrive exactly when the first request is slow = gap widest. A transaction does NOT close it (not a lock). Fix: UNIQUE key — Postgres checks and writes as one action and makes a same-key insert WAIT; different keys never clash or wait
- **Who decides "same request"?** — only the shop: it makes the key once per intended action and resends it on retries. Comparing `input` isn't enough (two real refunds on one order look identical). Engine compares the key text exactly

## Why we chose this
- **pgx instead of `database/sql` + `lib/pq`** — lib/pq is in maintenance mode; pgx is the actively maintained, Postgres-specific driver with a built-in pool. With lib/pq we'd get fewer fixes and no native pool.
- **Ping at startup instead of finding out on the first query** — a dead DB should stop the engine immediately. Without the ping, the engine looks healthy, calls the LLM, then crashes on the save: wasted call, confusing error far from the cause.
- **Append-only event rows instead of one `current_step` column we update** — replay needs each finished step's saved result (LLM's "approve", Stripe refund id), not just "we're at step 3". With an updated column, after a crash there are no saved answers to replay with, and no history to debug.
- **Run a migration + record it in ONE transaction instead of two separate writes** — crash between them → tables exist but "001 done" missing → every restart re-runs 001 → "table already exists" → engine stuck forever.
- **Record applied migrations in a DB table instead of a file** — the record must describe the DB it lives in; a fresh DB has an empty record, so everything runs.
- **Caller says the event number (`seq`) instead of the DB picking the next free one** — passing seq means "I'm writing based on the history I read". With DB-picked numbers every save succeeds: 5 workers → 5 refund events, nobody is told about the clash, and replay misaligns steps with results.
- **Optimistic concurrency instead of locking first (pessimistic)** — clashes are rare, so don't pay for a lock on every write. Downside: losers already DID the step (paid LLM call, or a Stripe refund!) before their save is refused. When clashes are frequent or the step is costly, lock first — but a lock held by a dead worker blocks forever → leases (stage 3). Final design: lease + seq check as safety net.
- **Caller opens/commits the transaction instead of AppendEvent committing its own** — if AppendEvent committed by itself, StartRun's run row and event #1 would be two separate saves: crash between them → a run with no first page. The caller is the only one who knows which writes belong together.
- **One `AppendEvent` taking an interface instead of two functions (pool / tx versions)** — two copies of the INSERT + conflict check drift apart: fix a bug in one, forget the other.
- **Match saved steps by position instead of by name** — the same step name can run several times (a loop of `send_email` to 3 customers). By name, "is send_email saved?" is already yes after the 1st → the 3rd customer never gets an email (or gets the 1st one's result). Position says exactly which call it is; the name is kept only as a sanity check (1.6).
- **Status = existence of an event instead of a `status` column (pending → done)** — a status column needs two writes per step and edits rows (breaks append-only); a crash between them leaves a "pending" row nobody can interpret.
- **Stop on a mismatch instead of guessing what the developer meant** — stopping costs a delay and the diary stays intact (fixable); a wrong guess acts on the outside world (wrong result passed on, refund run again) and can't be undone. The engine can't know the developer's intent.
- **Mark `failed` only for permanent errors (non-determinism), keep `running` for temporary ones** — marking every error failed means a 2-minute mail outage kills the run forever (no worker retries it); treating non-determinism as temporary means workers retry it forever and it fails the same way every time.
- **Engine finishes the run (Execute) instead of the agent code** — one place decides how a run ended; an agent developer can't forget to finish it or finish it wrongly.
- **Polling instead of notifications (for now)** — notifications get lost while the worker is down; polling can't miss a run because the runs table IS the to-do list. Cost: up to 1s delay and a query every second, fine at our size.
- **Worker keeps no state in memory between passes** — everything comes from Postgres each pass, so a restarted (or different) worker resumes correctly; in-memory state dies with the process.
- **Only one worker in stage 1** — two workers would execute the same runs (double refunds); safe concurrency needs leases (stage 3).
- **Docker Postgres for tests instead of mocks** — the engine's correctness depends on real Postgres behavior (transactions, constraints); a mock would hide exactly the bugs we care about.

## Code to know
- `internal/db/db.go → Connect` — makes the (empty) pool, pings to prove Postgres is reachable, closes the pool and returns an error if not.
- `internal/db/migrate.go → applyOne` — runs one SQL file and writes "done" in the same transaction: both happen or neither.
- `internal/store/runs.go → StartRun` — opens a tx from the pool, inserts the run, passes `tx` to AppendEvent for event #1, commits both together.
- `internal/engine/step.go → Resume` — loads the diary: keeps StepCompleted events in order (`saved`) and remembers `lastSeq`. Runs nothing.
- `internal/engine/step.go → Step` — call #i: if `i < len(saved)` return saved[i]'s result without calling work; else run work and save it as event lastSeq+1. Failed work saves nothing.
- `internal/engine/step.go → Step (name check)` — in the replay branch, saved name ≠ requested name → `ErrNonDeterminism`, before work could run.
- `internal/engine/execute.go → Execute` — refuses finished runs, resumes, runs the agent, then switch: nil → completed, ErrNonDeterminism → failed, other error → nothing (stays running).
- `internal/store/runs.go → FinishRun` — final event + `UPDATE … WHERE status='running'` in one transaction; RowsAffected ≠ 1 → error → rollback.
- `internal/engine/worker.go → RunWorker` — loop: find running runs → registry lookup → Execute → `select` wait-or-stop. No memory between passes.
- `internal/store/events.go → AppendEvent` — inserts event #seq; a unique-key clash (Postgres code 23505) becomes `ErrConflict`, so exactly one writer wins.

## Weak spots
Spaced repetition: each spot has a level and a due date. Correct when due → level up; partly/wrong → back to L0.
Intervals: L0 next quiz · L1 1 day · L2 3 days · L3 1 week · L4 2 weeks · L5 monthly (mastered, still asked). Never removed.

**L0 (ask at the next quiz)**
- **Who does what: StartRun / Execute / Resume / Step** — StartRun: run row + RunStarted in one tx, returns the id. Worker → Execute: refuses finished runs → Resume (loads the diary, runs nothing) → agent code → Step per step (replay or run+save) → FinishRun. Knew the flow, not the roles. Resume runs NOTHING (only loads the diary); Step is what skips Stripe, by checking position i < number of saved steps. Registry lookup happens in the worker loop, before Execute. Memory hook: **Resume = Read, Step = Skip-or-do**; Execute only calls them and finishes the run. `⚠️12-07 ⚠️12-07 ⚠️12-08`

**L1 (due 2026-12-09)**
- **`down` vs `down -v`** — `-v` deletes the volume = all data (`up` only starts Postgres; the engine's Migrate then recreates EMPTY tables). To keep data: `down` or `stop`; to test an engine restart, don't touch Docker at all. `⚠️12-06 ⚠️12-07 ✅12-08`

**L1 (due 2026-12-08)**
- **Non-determinism without a code change** — branching on the clock: at 12:01 the code asks for `send_evening_email`, the diary has `send_morning_email` → ErrNonDeterminism, run stops (nothing is sent). Fix: read the clock inside a Step (replay hands back the saved Friday automatically; agent code never needs an "am I replaying?" branch). Same with a Go map loop (random order): replay carol→alice→bob gives Carol Alice's saved result (no email), Alice Bob's, and Bob gets a 2nd email; the name check can't see it. Fix: sorted list. `⚠️12-07 ⚠️12-07 ✅12-07`
- **What the loser does after ErrConflict** — deletes nothing (append-only; its save never landed): throws away its in-memory result, stops, reloads and follows the winner. Never re-saves as #4. The error can't undo its REAL-WORLD action (its Stripe refund). `⚠️12-07 ⚠️12-07 ✅12-07`
- **Lost reply → duplicate start** — with today's StartRun, 4 attempts = 4 runs = 4 refunds. Fix: idempotency key, and the shop sends the SAME key on every retry of that request. `⚠️12-07 ⚠️12-07 ✅12-07`
- **Position vs name matching** — a name lookup asks "is there a `send_email` row?" → YES for every call (it never says which one), so all 3 calls skip. A position counter moves one row per call, so call 3 finds no row and sends. `❌12-07 ⚠️12-07 ✅12-07`
- **Pool vs ping** — creating a pool does not connect; only the ping (or first query) does, so we ping at startup. The pool has a MAX size (pgx: CPU cores, min 4 → 8 here); extra requests wait in line. `⚠️12-06 ⚠️12-07 ✅12-07`
- **Cost of optimistic concurrency** — the real waste isn't DB connections, it's the step itself: losers already called the LLM / Stripe before their save was refused. Frequent clashes → lock first (lease). `⚠️12-07 ✅12-07 ✅12-07`
- **DB down mid-run** — not saved = didn't happen: the unsaved step re-runs on replay. Fine for an LLM call, dangerous for side effects (Stripe). `⚠️12-06 ✅12-06 ✅12-07`
- **Failed step saves nothing** — on error Step writes no event (it does NOT save the error); the next execution retries the step. `⚠️12-07 ✅12-07`
- **Leaked transaction ≠ crash** — no crash = connection stays open, Postgres frees nothing; leaks drain the pool until the engine freezes. `defer tx.Rollback` prevents it. `❌12-07 ✅12-07`

## Interview lines
- **"What is this project?"** — A durable execution engine for LLM agents: it records every completed step in Postgres, so a crashed run resumes from its last step instead of starting over, and tool calls like payments never run twice. Like a small Temporal, built from scratch in Go.
- **"What happens if the DB dies mid-run?"** — Anything not committed to Postgres is treated as not done; on recovery, replay re-runs that step. That's safe for pure steps, and for side effects like payments we add idempotency keys.
- **"Optimistic vs pessimistic concurrency?"** — Optimistic: don't lock, detect the clash on write (we use a unique key on (run_id, seq)); cheap when clashes are rare. Pessimistic: lock first; better when clashes are frequent or wasted work is expensive, but needs expiry (leases) so a dead holder can't block forever.
- **"Why `defer tx.Rollback()` right after `Begin`?"** — It guarantees every exit path either commits or rolls back. Without it, an early return leaves the transaction open on a live connection; Postgres won't free it, so leaks drain the pool and the service freezes without ever crashing.
- **"Why is a timeout worse than an error?"** — An error is an answer; a timeout is not: the other side may or may not have done the work. Retrying risks doing it twice, not retrying risks never doing it — so side-effecting calls need an idempotency key that makes the retry safe.
- **"What is non-determinism in durable execution?"** — Replay re-runs the agent code and feeds it saved answers, so the code must make the same steps in the same order every time. Clock reads, random numbers and code changes break that; we detect it by checking each replayed step's name and stop instead of guessing, and the fix is to put anything that varies inside a recorded step.
- **"How do you handle failures in a long-running workflow?"** — Split them: temporary failures (timeouts, a service down) leave the run alive to be retried; permanent ones (code no longer matches history) mark it failed so it isn't retried forever. Because every finished step is saved, retrying is cheap: replay skips done work.
- **"Why poll instead of using notifications?"** — A notification sent while the worker is down is gone; with polling the database table is the to-do list, so a restarted worker finds everything it missed. Production systems often combine both: a notification to wake up fast, polling as the safety net.
- **"Walk me through a run (30s)."** — The caller's request becomes StartRun: a runs row plus a RunStarted event in one transaction, and the run id goes back. A worker polling for running runs calls Execute, which Resumes the run by loading its event history, then runs the agent code; each Step returns the saved result if that step is in history, otherwise does the work and appends an event. If the worker crashes, the next one replays from the history and continues at the first unsaved step; when the agent returns, FinishRun writes RunCompleted and the status in one transaction.
- **"At-least-once or at-most-once?"** — We save after the work, so a crash in between repeats it: at-least-once. Saving first would risk never doing it: at-most-once. We pick at-least-once and make repeats harmless with idempotency keys, which gives effectively-exactly-once.
- **"What is a transaction?"** — A group of writes that is all-or-nothing: they all become visible at commit, or none do; if the client crashes before commit, Postgres discards them. It can't undo side effects outside the database, like a payment.
