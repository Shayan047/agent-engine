# agent-engine

A durable execution engine for LLM agents, written in Go with Postgres as the single source of truth.
Agent runs survive crashes and resume from the last completed step instead of starting over.

## What it can do (after stage 1)

- **Start a run**: creates the run and its first event in one transaction and returns a run id.
- **Record every finished step**: each step's result is appended to an event log (`events`), never edited.
- **Replay after a crash**: the agent code runs again from the top; steps already in the log return their saved result without calling the outside world again (no second LLM call, no second Stripe refund).
- **Detect changed code**: if the agent asks for a different step than the one recorded at that position, the run stops with a non-determinism error instead of handing out the wrong result.
- **Finish runs**: `completed`, `failed` (permanent errors), or left `running` (temporary errors, retried).
- **Worker**: a polling worker finds unfinished runs by itself, so a restarted worker picks up exactly where a crashed one stopped.

**Not yet** (later stages): a crash *between* a side effect and its save still repeats it; duplicate "start" requests create duplicate runs (stage 2, idempotency keys); only one worker may run at a time (stage 3, leases).

## Run it

```sh
docker compose up -d              # Postgres on localhost:5432 (db/user/password: engine)
go test ./... -count=1            # the test suite (needs Postgres running)
```

Watch a crash and recovery (two terminals):

```sh
go run ./cmd/engine               # terminal 1: the worker (fake steps take 2s each)
go run ./cmd/demo start           # terminal 2: start a refund run
```

Press **Ctrl+C** in terminal 1 while it is mid-run (a real crash), then start `go run ./cmd/engine` again.
Steps already in the log come back without a 🔴; only unfinished steps really run.

Drive a run by hand instead of using the worker:

```sh
go run ./cmd/demo start
go run ./cmd/demo run 1 --crash-after refund   # dies right after the refund step is saved
go run ./cmd/demo run 1 --with-fraud-check     # "new code" with an extra step → non-determinism, run fails
go run ./cmd/demo run 1                        # (on a fresh run) resumes and completes
```

Connection string: `postgres://engine:engine@localhost:5432/engine?sslmode=disable`

## Layout

- `cmd/engine/` — the worker program
- `cmd/demo/` — start runs and execute them by hand
- `internal/db/` — Postgres connection and embedded migrations (`internal/db/migrations/`)
- `internal/store/` — runs and the event log: StartRun, AppendEvent, LoadHistory, FinishRun
- `internal/engine/` — Step + replay, Execute, the worker loop
- `internal/agents/` — the example refund agent (fake LLM, Stripe and email)
