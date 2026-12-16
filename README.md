# agent-engine

A durable execution engine for LLM agents, written in Go with Postgres as the single source of truth.
Agent runs survive crashes and resume from the last completed step instead of starting over.

## What it can do (after stage 3)

- **Start a run**: creates the run and its first event in one transaction and returns a run id.
- **Record every finished step**: each step's result is appended to an event log (`events`), never edited.
- **Replay after a crash**: the agent code runs again from the top; steps already in the log return their saved result without calling the outside world again (no second LLM call, no second Stripe refund).
- **Detect changed code**: if the agent asks for a different step than the one recorded at that position, the run stops with a non-determinism error instead of handing out the wrong result.
- **Finish runs**: `completed`, `failed` (permanent errors), or left `running` (temporary errors, retried).
- **Worker**: a polling worker finds unfinished runs by itself, so a restarted worker picks up exactly where a crashed one stopped.
- **Many workers at once**: start as many worker programs as you like. Each run is **claimed** by one worker (`FOR UPDATE SKIP LOCKED`), so no two workers execute the same run.
- **Leases and heartbeats**: a claim expires (`LEASE`, default 30s, on the database clock). A working worker extends it every LEASE/3; a crashed worker's beats stop, and another worker takes the run over within one lease and replays it.
- **Stops when it loses a run**: if a worker finds its lease was taken over, it cancels that run and moves on.
- **Fencing tokens**: every claim gets a new number, and the database refuses diary writes carrying an old one, so a worker that froze and woke up can't write to a run it no longer owns.
- **Safe senders**: every worker program has an email sender; each one claims outbox rows before delivering them, so an email goes out once, not once per worker.
- **Safe to start twice**: the caller sends an idempotency key, so a retried "start" returns the same run. The same key with a different request is refused.
- **Safe tool calls**: every step gets a stable key (`run<id>-step<position>`). A refund repeated after a crash sends the same key, so a provider that remembers keys (like Stripe) moves the money once.
- **Emails through an outbox**: the request to send is saved in the same transaction as the step, and a background sender delivers it. No email is lost; a crash at the wrong moment can deliver one twice, with the same message id.
- **Chaos tested**: three real worker programs share 30 runs while a random one is killed and replaced every few hundred milliseconds. The test then checks that every run completed, money moved exactly once per order, every email arrived, and duplicate emails are no more than the kills explain.

Stripe and the mail provider are local fakes with their own Postgres tables; no real services are called.

**Not yet** (later stages):
- One undeliverable email blocks the ones behind it, and there are no retry limits, timeouts or timers (stage 4). A call that hangs forever keeps its run's lease alive forever.
- After a failed sender pass, its untried emails stay claimed until the claim expires (up to LEASE of extra delay).
- The chaos test kills workers but can't freeze them, so stale workers are only covered by unit tests.
- Don't insert steps into an agent while its runs are in progress: positions shift, so an unsaved step gets a new key.
- Provider keys expire (Stripe: about 24 hours), so a run resumed days after crashing inside a refund could refund again.

## Run it

```sh
docker compose up -d              # Postgres on localhost:5432 (db/user/password: engine)
go test ./... -count=1            # the test suite (needs Postgres running)
```

Watch a crash and recovery (two terminals):

```sh
go run ./cmd/engine               # terminal 1: the worker (fake steps take 2s each)
go run ./cmd/demo start 777       # terminal 2: refund order 777 (again with 777 → the same run)
```

Press **Ctrl+C** in terminal 1 while it is mid-run (a real crash), then start `go run ./cmd/engine` again.
Steps already in the log come back without a 🔴; only unfinished steps really run.

Several workers (three terminals, PowerShell shown; slow steps make takeovers easy to watch):

```sh
$env:LEASE="25s"; $env:STEP_DELAY="5s"; go run ./cmd/engine   # terminal 1: worker A
$env:LEASE="25s"; $env:STEP_DELAY="5s"; go run ./cmd/engine   # terminal 2: worker B
go run ./cmd/demo start 105                                    # terminal 3: a refund
```

The worker that prints `claimed run 1` owns it. Press Ctrl+C there while it's calling Stripe: once its
lease runs out, the other worker claims run 1, replays "decide" from the log and redoes only the rest.

Run only the chaos test and see its numbers (kills, Stripe calls, money moved, emails):

```sh
go test ./internal/chaos -v -count=1
```

Drive a run by hand instead of using the worker (with no worker running):

```sh
go run ./cmd/demo start
go run ./cmd/demo run 1 --crash-after refund   # dies right after the refund step is saved
go run ./cmd/demo run 1 --crash-inside refund  # (on a fresh run) dies after Stripe refunded, before the save
go run ./cmd/demo run 1 --with-fraud-check     # "new code" with an extra step → non-determinism, run fails
go run ./cmd/demo run 1                        # (on a fresh run) resumes and completes
```

By hand, the email only reaches the outbox; the sender inside `cmd/engine` delivers it.

Worker settings (environment variables): `DATABASE_URL`, `STEP_DELAY` (default `2s`), `POLL_EVERY` (`1s`), `LEASE` (`30s`: how long a claim on a run or an email lasts without a heartbeat), `AGENT_NAME` (`refund`).

Connection string: `postgres://engine:engine@localhost:5432/engine?sslmode=disable`

## Layout

- `cmd/engine/` — the worker program
- `cmd/demo/` — start runs and execute them by hand
- `internal/db/` — Postgres connection and embedded migrations (`internal/db/migrations/`)
- `internal/store/` — runs (claims, leases, fencing), the event log and the outbox table
- `internal/engine/` — Step + replay, Enqueue, Execute, the worker loop with heartbeats, the outbox sender
- `internal/agents/` — the example refund agent
- `internal/fakestripe/`, `internal/fakemail/` — stand-ins for the outside services
- `internal/chaos/` — the chaos test (three workers, random kills)
- `internal/testutil/` — small helpers shared by tests
