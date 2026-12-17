# Stage 4 — Retries, timeouts, durable timers, signals (record)

Raw material for the final case study. Started 2026-12-16. Written from both sides: what Claude
built and explained, and what I (Shayan) asked, got wrong, pushed back on and worked out myself.

## Goal

Stage 3 left runs that fail in slow or stubborn ways: a Stripe call that hangs forever keeps its
lease alive through the heartbeat, a temporary error is retried every second forever with no
limit, one bad email blocks the outbox, and an agent can't "wait 3 days" or "wait for a manager
to approve". Stage 4: every step has a time limit, retries slow down and stop, and runs can sleep
and wait for outside signals without holding a worker.

## How the stage started

- **Plan:** Claude listed 12 chunks (4.1–4.12): step timeouts, failures in the diary, backoff
  with jitter, retry limit, permanent errors, outbox retries + dead letters, durable timer,
  parked runs, signals table, WaitForSignal, wait with a deadline, chaos with flaky Stripe. I
  read the first chunks closely and OK'd the rest, to understand them as we get there.
- **Warm-up:** skipped, I had just answered 9 questions in the stage 3 review.
- **Feedback:** asked for shorter explanations from now on, so they're easier to read.

## Chunk by chunk

### 4.1 Step timeouts — `da33129`

- **Claude built:** `Step` runs the work under a child ctx with a deadline
  (`DefaultStepTimeout` 30s, or `engine.Timeout(d)` per step, a functional option). If OUR
  deadline stopped the work, Step returns `ErrStepTimeout` (temporary, nothing saved); the save
  uses the parent ctx. The refund agent's LLM step gets 3 minutes.
- **What I asked, before the code:** "An LLM call is slower than usual but not hung; the timeout
  stops it and another worker calls the LLM again?" → yes, that's the real cost of a timeout
  that's too short: a paid call thrown away, and if every call is slower than the limit the run
  never finishes. This changed the design: Claude had planned one limit from the worker config;
  we made it **per step** (LLM 3 min, Stripe 30s), with the rule "a timeout catches hung, not
  slow". Streaming idle timeouts noted for later.
- **Correction from Claude:** the first explanation said a late result is refused; the code
  saves a late *successful* result (the fence protects the save, refusing it only wastes the
  call). Claude said so in the walkthrough.
- **Test:** `TestStepTimeoutCutsOffHungWork` — a hung Stripe (waits on `ctx.Done()`) with a
  100ms limit returned after 101ms with `ErrStepTimeout`; the diary had only RunStarted; the
  retry sent the same key `run2026-step1` both times and saved the step.
- **Predictions:** ~100ms ✅; "2 events: RunStarted + the LLM decision" ❌ (only RunStarted:
  the test has no LLM step, and the timed-out step saves nothing); same key ⚠️ (right, but
  said "same run, different workers": it's run id + position, and it matters because the hung
  call may already have refunded).
- **Quiz:**
  1. Why save with the parent ctx, not `workCtx`? ❌ Said cancelling `workCtx` stops the
     worker. It's a child: it stops only the work. The risk is a result at 2m59.9s whose save
     is cut off by the almost-expired deadline → thrown away → LLM paid again.
  2. Every Stripe call takes 35s with a 30s limit, 1,000 runs ✅: no run ever completes, each
     retry adds load on Stripe. I asked whether later chunks solve this (yes, partly: 4.3–4.4).
  3. Review: A frozen, B took over, A wakes up and saves ✅: the old fence token refuses the
     save; money moves once because of the key, a different mechanism.
  - After the quiz I didn't understand worker ctx / run ctx / workCtx at all; asked for a
    step-by-step walk from "a worker gets a run". Claude explained them as three stop buttons
    (worker → run → step; pressing one presses everything below, never above). Claude also
    corrected the notes: in `main.go` the worker ctx is `context.Background()`, nobody presses
    it (Ctrl+C just kills the program); tests press it.
  - "So after a timeout the same worker retries from exactly there?" ⚠️ → no: the run is
    released with a pause, any worker claims it, re-runs from the top and replays the saved
    steps; it only *looks* like "from there".
  - "And if the run ctx is pressed instead?" → same in Execute; `work` sees the lease was lost,
    walks away with no pause, and the new owner continues.

### 4.2 Failures go in the diary — `8783fe6`

- **Claude built:** a failed attempt writes `StepFailed {name, attempt, error}` through the
  same fenced `AppendEvent` (`recordFailure`); `Resume` counts them since the last
  `StepCompleted`; replay ignores them. Nothing recorded for a lost lease / shutdown.
- **What I asked:** "a new row for every failed attempt, and counting them tells us when to stop
  at the limit?" ✅ (count is per step; can be too low, never too high). "A step fails when the
  third party errors, not when the worker crashes?" ✅ mostly: ANY error from the work counts
  (Stripe, our timeout, a bug); a crash or a lost lease isn't recorded.
- **Test:** `TestFailedAttemptsAreCounted` — Stripe down twice (each a fresh Resume), works on
  attempt 3, a 4th execution replays without calling Stripe, an email step cut off by a lost
  lease. Diary: `RunStarted StepFailed StepFailed StepCompleted`; Resume counted 2.
- **Predictions:** count 2 ✅; no row for the lost lease ✅; the diary ❌ at first: I predicted
  the whole agent (LLM step, email, RunCompleted). I pushed back: Claude's description never
  said there was no LLM step. Without it, my answer still had "email queued" (contradicting my
  own "no row") and RunCompleted (only Execute writes it). Re-answered right. Agreed rule: when
  a test runs only part of the agent, Claude says which steps exist and whether Execute runs.
- **Stopped for the day** before the code review and quiz; the quiz was the next day's warm-up.
- **Quiz (2026-12-17):**
  1. StepFailed events instead of an `attempts` column? ⚠️ "Our design is append-only": the
     label, not the reason. A column must be reset after each successful step and keeps no
     error history; events count per step for free and keep every error.
  2. A step that crashes the worker every time, 50 crashes? ⚠️ Got "retried forever", but said
     "we can't count failures yet". We can; a crash just writes nothing, so the count stays 0
     and the retry limit never sees it. A real gap (poison run) left open.
  3. Review: save on `workCtx` at 2:59.9? ❌ "I forgot" (second miss in a row). Memory hook
     added: the timer is for the call, not for our save.

### 4.3 Backoff with jitter — `911c64e`

- **Claude built:** `backoff(base, attempt)` — full = base doubled per attempt, capped at 5 min;
  wait = half fixed + a random amount up to the other half. A failed attempt returns a
  `StepError` with its attempt number; `work` reads it with `errors.As` and releases the run
  with `lease = now() + wait`. No sleep in the worker.
- **What I asked:** "Where are we using randomness?" → only in the jitter, in the worker (not
  agent code, so replay never sees it). "So the lease + wait is the randomness?" → no: the
  doubling part is fixed, only the extra is random; the lease just stores the wait. "Why use
  random?" → the thundering herd (1,000 runs that failed together retry together and knock a
  recovering Stripe over again; stadium exits). Asked for an example table; then worked out
  myself: "it's not doubling every time, the double is the threshold; with luck we can get the
  full double" ✅ (the limit doubles; the wait lands in [full/2, full]).
- **Tests:** no database needed. `TestBackoffDoublesAndCaps` (attempt 1: 0.5–1s … attempt
  10+: 2m30s–5m) and `TestBackoffJitterSpreadsRetries` (1,000 runs on attempt 3 → 1,000
  different waits, 2.002s–3.999s). Docker Desktop was off at first: every DB test failed with
  "connection refused"; ran the suite again once it was up, all green.
- **Predictions:** attempt 4 = 8s ⚠️ (that's the top: 4–8s); attempt 12 = 5 min ⚠️ (top of
  2m30s–5m); 1,000 runs "on luck" ⚠️ (luck picks where in 2–4s, the range is fixed). I hadn't
  seen the half-fixed part of the formula.
- **Quiz:**
  1. Why not `time.Sleep` 4 min in the worker? ⚠️ "The worker is stuck and useless" — missed
     that the wait wouldn't be durable (a crash forgets it) and that the run stays claimed; many
     failing runs → all workers asleep.
  2. Stripe back at 10:00 after 12 failures, longest wait + no cap? ✅ 5 min; without the cap
     up to ~34 min at attempt 12, and it keeps growing (days by attempt 20).
  3. Review: Postgres queue vs Kafka ⚠️ "one place of truth, writes together" — the right idea,
     but not the crash: save in Postgres → crash before publishing → run stuck; or publish
     first → crash before the commit → work on a step that was never saved.
- **Notes:** LEARNING.md passed 300 lines; the stage 3 topics were compressed (50 → 19
  entries' worth of lines), why-we-chose and weak spots kept whole.
