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
