# Stage 1 — Event log + replay (record)

Raw material for the final case study. Dates: 2026-12-06 → 2026-12-07.

## Goal

Make an agent run survive a crash: record every finished step in Postgres, and after a crash
re-run the agent code from the top while answering finished steps from the record
instead of doing them again.

## What was built (8 chunks)

| Chunk | What | Commit |
|---|---|---|
| 1.1 | Connect to Postgres with a pgx pool + ping at startup | 45b8dc1 |
| 1.2 | `runs` + append-only `events` tables, embedded migration runner | 0bdf741 |
| 1.3 | AppendEvent (unique `(run_id, seq)` → `ErrConflict`) + LoadHistory (1.4 merged in) | 5ea20e2 |
| 1.4 | StartRun: run row + RunStarted in one transaction (`DBTX` interface) | d6ca156 |
| 1.5 | Step + replay by position; hand-driven demo CLI | 0d3f2dd |
| 1.6 | Name check → `ErrNonDeterminism` | 4450625 |
| 1.7 | Execute + FinishRun: completed / failed / left running | 7a906b8 |
| 1.8 | Polling worker + registry; `cmd/engine` becomes the worker | 2342650 |

## Chunk by chunk (added 2026-12-09)

Rebuilt from this record and `LEARNING.md`: the stage 1 conversations themselves are gone, so
the exact moment each question came up inside a chunk wasn't recorded. Where a topic can't be
tied to one chunk, it says so.

### 1.1 Connect to Postgres (+ setup)
- **Claude built:** a pgx connection pool and a ping at startup; docker compose with a healthcheck.
- **What came up:** I thought a pool opens several connections up front, and wasn't sure where
  a ping goes. Container vs volume and `down` vs `down -v` came up during setup.
- **New to me:** a pool starts empty and keeps connections once opened (and has a maximum size,
  8 here); ping = fail in second 1 instead of on the first real query; a volume keeps the data
  when the container is thrown away; `-v` deletes it.
- **Tested:** connect + ping against the real Postgres.

### 1.2 Tables + migrations
- **Claude built:** `runs` and the append-only `events` table (unique `(run_id, seq)`), and a
  migration runner that applies each SQL file and records it in the same transaction.
- **What came up:** what happens when two engines migrate at once (I predicted correctly: one
  set of tables); how Postgres knows we crashed (the connection closes → it rolls back).
- **New to me:** append-only history instead of a progress column; migrations recorded inside
  the database they describe; `//go:embed`.

### 1.3 AppendEvent + LoadHistory
- **Claude built:** save event #seq; a clash on `(run_id, seq)` becomes `ErrConflict`.
- **What I asked:** whether an event is a request or work in progress (→ a diary entry of
  something already finished); whether a worker is a thread (→ a process running agent code).
- **New to me:** optimistic concurrency; goroutines; flaky tests; the caller passes the event
  number so a clash is detected; the real cost of a lost race is the step already done (an LLM
  call or a refund), not a database connection.
- **Tested:** 10 goroutines write the same event number → exactly 1 wins; run 20 times (200
  racers), never flaky.

### 1.4 StartRun
- **Claude built:** the run row + event #1 `RunStarted` in one transaction; `AppendEvent` takes
  either the pool or a transaction (`DBTX`).
- **What came up:** I was confused why AppendEvent accepts both; it clicked as two callers with
  different needs, and I put it as `f(a, b)` where the caller decides `b`. Crash vs bug in a
  transaction (→ `defer tx.Rollback()`). A lost reply to the shop creates a duplicate run →
  became stage 2's first chunk.
- **New to me:** a single INSERT is already all-or-nothing; a leaked transaction freezes the
  engine without crashing it; Rollback after Commit does nothing.

### 1.5 Step + replay, demo CLI
- **Claude built:** `Step` returns the saved result if the step is in the diary, otherwise does
  the work and saves it; `Resume` loads the diary; a demo CLI, one process per command.
- **What came up:** where the recipe lives (in the code, not the DB); how "done" is known
  (existence of an event); position vs name (wrong at first, clicked with a table of three
  `send_email` rows); what happens to a failed step (I thought the error is saved; nothing is).
- **New to me:** replay by position; process vs thread vs goroutine; PIDs; "not saved = didn't
  happen"; a timeout is worse than an error because we don't know if it happened.
- **Demoed:** watched `runs`/`events` fill up in DBeaver, command by command, with
  `--crash-after` and a fresh process (new PID) resuming.

### 1.6 Name check
- **Claude built:** a replayed step's saved name must match the requested name, else
  `ErrNonDeterminism` before any work runs.
- **What came up:** deploying changed code mid-run; reading the clock or looping over a Go map
  breaks replay without any code change.
- **New to me:** non-determinism; stop instead of guessing; read changing values inside a Step.
- **Tested:** with the name check switched off, `fraud_check` silently received the refund's
  result: proof the test checks the right thing.

### 1.7 Execute + FinishRun
- **Claude built:** Execute runs the agent and decides completed / failed / leave running;
  FinishRun writes the final event + status in one transaction with `WHERE status='running'`.
- **What I asked:** "If I UPDATE twice it just updates twice, so how is RowsAffected 0?" → led
  to compare-and-set. I mixed up what FinishRun's transaction contains.
- **New to me:** conditional update (compare-and-set); temporary vs permanent failures.

### 1.8 Worker loop
- **Claude built:** a polling worker with a registry (`"refund"` → the refund agent);
  `cmd/engine` became the worker.
- **What came up:** polling vs notifications (I added that storing notifications in a table is
  just polling that table); one worker runs everything in sequence; I arrived at leases and
  heartbeats before they were taught. At-least-once vs at-most-once and Go map order came up
  around here and in the stage review.
- **New to me:** `select` on channels; a worker that keeps nothing in memory can be replaced by
  any other.
- **Demoed:** Ctrl+C on the worker mid-run (a real crash); restarting it, it found the
  half-done run and finished only the missing steps.

## Cases covered at the end of stage 1
- A crash between steps → replay skips saved steps and continues.
- Two writers saving the same step → exactly one wins (`ErrConflict` for the rest).
- A crash in the middle of a transaction → Postgres discards it (no half-written run).
- Agent code changed under a running run → detected and stopped (`ErrNonDeterminism`).
- Temporary failures retried, permanent ones marked failed.
- A restarted worker finds unfinished runs by itself.

## Cases still open at the end of stage 1
- A crash after a side effect but before its save → the side effect happens again (double refund).
- A lost reply to the shop → its retry starts a second run.
- Two workers would execute the same run.
- Non-determinism the name check can't see (Go map order with same-named steps).
- A timeout leaves us not knowing whether the step happened.

## Results

- 12 tests against a real Postgres (no mocks), including:
  - a race test: 10 goroutines write the same event number, exactly 1 wins (run 20× in a row, 200 racers, never flaky);
  - a replay test: the agent "crashes" at the email step; on re-execution the fake LLM and Stripe are called once in total, and the LLM's changed answer ("deny") is never seen because the saved "approve" is replayed;
  - a changed-code test, a temporary-vs-permanent failure test, and a worker test that completes runs it was never told about and retries a failed step on a later pass.
- Proof the tests test the right thing: with replay switched off the replay test fails with `llm=2 stripe=2`; with the name check switched off, `fraud_check` silently receives the refund's result.
- Hands-on: watched `runs`/`events` fill up in DBeaver one command at a time; killed the worker with Ctrl+C mid-run and watched a new process (different PID) find the run and finish only the missing steps.
- End-of-stage review: 4/6 fully correct, 2 partly.

## Weak areas: what I misunderstood → what made it click

- **Connection pool.** Thought a pool opens several connections up front. Clicked with the restaurant example: the pool starts with zero "waiters", hires one when the first customer arrives and *keeps* them, so the cost is paid once per connection, not per query. Later forgot the pool's maximum size (8 on this laptop) and that extra requests wait in line.
- **Ping.** Unsure whether a ping goes to "Postgres servers" or "our DB": they are the same program, running in our own Docker container.
- **Container vs volume, `down -v`.** Didn't know `-v`; partly wrong twice. Laptop (container, disposable) vs external drive (volume, keeps the data).
- **Crash vs bug in a transaction.** Assumed Postgres would free a connection left open by a bug, like after a crash. Clicked: a crash hangs up the line, a bug leaves the line alive, so the transaction and connection stay held until the pool drains and the engine freezes → `defer tx.Rollback()` right after `Begin`. Also learned Rollback after Commit is a no-op.
- **Why `AppendEvent` accepts a pool or a transaction.** Confused at first. Clicked when split into two callers with different needs: StartRun has a *pair* of writes (needs a transaction), a step save is a *single* write (already all-or-nothing). Rephrased it myself as `f(a, b)` where the caller decides what `b` is.
- **What an event and a worker are.** Asked whether an event is a request or work in progress → it's a diary entry of something already finished. Asked whether a worker is a thread → a process running agent code (PIDs are real).
- **Where the recipe lives.** Thought it might be in the database → it's agent code compiled into the worker; the database only says which recipe (`runs.agent`) and how far it got (`events`).
- **How "done" is known.** Mixed up Resume and Step → two phases: Resume reads the diary once and runs nothing; each Step call checks "is there a saved step at my position?" Existence of an event = done; there is no status column on events.
- **Position vs name.** Wrong, then partly: knew the outcome but not the mechanism. Clicked with a table of three `send_email` rows: "is there a `send_email`?" is yes for every call; a counter moving one row per call gives the real answer. Correct in the stage review.
- **Cost of optimistic concurrency.** Thought the waste was database connections → the real waste is the step itself: the loser already called the LLM or Stripe before its save was refused.
- **Lost reply → duplicate start.** Described the fix instead of today's behaviour, then missed that the retry must reuse the *same* key. Correct in the stage review.
- **Failed step.** Thought Step saves the error → it saves nothing, so the step is retried.
- **The loser after `ErrConflict`.** Thought it should delete its work → nothing of its own is in the diary; it drops its in-memory result and stops. What can't be undone is its real-world action. Correct in the stage review (predicted the duplicate #4 would cause a non-determinism failure on replay).
- **Non-determinism without a code change.** Thought the clock case would send the wrong email → it stops with `ErrNonDeterminism`. Go map order: name check can't catch it; worked out partly who gets what.
- **What FinishRun's transaction contains.** Thought the email step's event was in it → it's a new RunCompleted event plus the status update; the step's own event was saved earlier.
- **Roles in the 30-second walkthrough.** Flow right, but couldn't say what Resume and Execute do.

## Strong areas

- Got "not saved = didn't happen" early, and *why* it's fine for an LLM call but not for Stripe: "the money has already left; only a human can fix it."
- Transactions: understood all-or-nothing quickly; predicted correctly that two engines migrating at once leave exactly one set of tables.
- Append-only events vs a `current_step` column; why the caller passes the event number.
- Timeouts: explained unprompted why a timeout is worse than an error (we don't know whether it happened).
- Arrived at leases + heartbeats before they were taught (a lock held by a crashed worker must expire).
- Polling vs notifications: added on my own that storing notifications in a table is just polling that table.
- Save-before-work: saw immediately that it turns double refunds into refunds that never happen (at-most-once).
- Asked the question that led to compare-and-set: "if I UPDATE twice it just updates twice, so how is RowsAffected 0?"
- Came up with my own analogy for replay (a cook taking over from another cook's notepad).

## Key design decisions

- Postgres as the single source of truth; real Postgres in tests instead of mocks.
- pgx instead of `database/sql` + `lib/pq`; ping at startup to fail fast.
- Append-only event log instead of updating a progress column.
- Migration and its "done" record in one transaction; the record lives in the database it describes.
- Optimistic concurrency (unique `(run_id, seq)`) instead of locking first, with leases planned for stage 3.
- Caller owns the transaction (`DBTX` interface) instead of AppendEvent committing by itself.
- Replay by position, name as a safety check; stop on mismatch instead of guessing.
- Work-then-save (at-least-once), to be made safe with idempotency keys in stage 2.
- Permanent failures mark a run failed; temporary ones leave it running for retry.
- Polling worker with no in-memory state between passes; one worker only until leases exist.

## How the way of working changed during the stage

- Asked for lean explanations on plumbing and depth only on core ideas.
- Quiz questions changed to concepts only, never "what does this line do".
- Started running everything myself (demo CLI, DBeaver, Ctrl+C crash) — understanding jumped when I could see it.
- Weak spots switched from "remove after two correct answers" to spaced repetition, and this per-stage record was added.
- Plan changes: 1.4 merged into 1.3; idempotent StartRun added as stage 2's first chunk (found through a quiz question); the process-kill test moved to stage 2 as the first chaos test.
