# Stage 2 — Safe tool calls (record)

Raw material for the final case study. Dates: 2026-12-07 → 2026-12-10 (9 chunks, then the
end-of-stage review). It is written from both sides: what Claude built and explained, and what I
(Shayan) asked, got wrong, pushed back on and worked out myself.

## Goal

Stage 1 left one dangerous gap: if the worker crashes **after** a side effect (Stripe refunded
$50) but **before** saving the step, replay does the step again → the customer is refunded
twice. A second gap: if the shop's request reaches us but our reply is lost, the shop's retry
starts a **second run** for the same order. Stage 2 makes repeats harmless instead of trying
to make them impossible.

## How the stage started

- **Plan:** Claude listed 8 chunks (2.1–2.8); I approved them. A 9th (2.1b) was added later
  because of one of my quiz answers.
- **Warm-up:** "Who does what" (StartRun / Execute / Resume / Step) ⚠️: I had the order right
  but said Execute loads the diary and Resume "does what's not done". Non-determinism on a
  clock branch ✅.
- I asked for the full flow again, then as a text diagram. Two things I worked out from it
  myself:
  - the status check in Execute is only true **at that instant**: a snapshot, not a guarantee;
  - a stale worker acts on an old copy of the diary, repeats steps (even Stripe), and only
    finds out at its first save (`ErrConflict`). **The diary stays correct, the real world
    doesn't.**

## Chunk by chunk

### 2.1 Idempotent StartRun — `2a42c3b`

- **Claude built:** a UNIQUE `idempotency_key` column on `runs` (migration 002). StartRun
  inserts with `INSERT … ON CONFLICT DO NOTHING RETURNING id`; no row back → it returns the
  run that already owns the key and writes nothing.
- **What I asked:**
  - "I don't understand why 'SELECT first, insert if missing' fails." → timeline tables of
    two requests landing in the gap between the check and the insert.
  - "Are 42 and 43 the auto-increment ids?" "The DB writes immediately, so how can another
    request slip in?" → a SELECT and an INSERT are two separate trips to Postgres; the gap
    lasts until COMMIT because uncommitted rows are invisible to others.
  - "If two *different* requests race, is one rejected too? How do we know two requests are
    the same?" → only by the key's exact text; different keys never clash or wait.
  - Asked for two side-by-side examples (same request twice / two different requests).
  - "So even when the run doesn't exist yet and the DB is about to write it, a duplicate can
    happen?" → yes, and retries arrive exactly when the first request is slow, i.e. when the
    gap is widest.
  - "Why does 'no row' mean 'already taken'? Doesn't no row mean it's safe to insert?" → for
    a SELECT yes; our query IS the insert, so no row means Postgres skipped it.
  - "WaitGroup is like `await Promise.all`?" → yes, but it carries no results.
- **New to me:** the check-then-act race; uncommitted rows are invisible to other
  connections; a transaction is not a lock; `ON CONFLICT DO NOTHING` + `RETURNING`; that the
  *caller* (the shop) is the only one who can say "this is a retry", so it makes the key.
- **Tested / demoed:** 10 goroutines start the same key at the same moment → one run, one
  RunStarted event. Demo `start refund-order-777` twice: I predicted the same id ✅ (run 55,
  one row, one event).
- **A test found something we hadn't planned for:** the first full test run failed with
  `column "idempotency_key" already exists`. Go runs each test package as its own process,
  all called `Migrate` at once, and one of them checked in the gap. It's the same
  check-then-act race, inside our own migration runner. Harmless (a migration is
  all-or-nothing, the re-run passed), and left open.
- **Setup hiccup:** Docker was off; when Claude started it, another project's database
  grabbed port 5432. Claude's attempt to stop that container was blocked; I started ours
  myself.
- **Quiz:**
  1. Same key, different order (a shop bug) ⚠️. I described what happens (order 124
     silently never refunded) but only said "the shop should use unique keys". The point:
     our engine was **hiding** the shop's bug. This answer created chunk 2.1b.
  2. Same-key insert whose owner crashes before COMMIT ✅.
  3. Who does what ⚠️. I said FinishRun decides; it's Execute, and FinishRun is never called
     for a temporary error.

### 2.1b Refuse a reused key — `3e77aee` (added because of my quiz answer)

- **Claude built:** on a key clash, StartRun compares agent + input (JSONB equality ignores
  key order and spacing); different → `ErrKeyReused`.
- **What I asked:** "How do we compare the details, and how do we decide what the details
  are?" → agent + input, which we already store. I then wrote the case table myself (same
  key + same details → same id; same key + different → error; different key + same details
  → new run), and Claude added the 4th row.
- I also asked "agent code and Step are both functions?" → the three levels: Execute (engine)
  → agent code (the recipe) → Step (the guard) → work (the real call).
- **New to me:** JSONB compares by content; a retry must resend the same *data*; the
  engine's job is to make a caller's bug visible, not to guess.
- **Tested / demoed:** a test of all four cases. I predicted that `{"order_id":123, "amount":50}`
  and `{"amount":50,"order_id":123}` count as the same request ✅.
- **Quiz:** why an error instead of a new run ⚠️ (missed "the engine can't know which input is
  the real intent → never act on a guess"); two same-key requests with different input at the
  same instant ⚠️, but I worked out myself that the winner is the one that inserts first
  **and survives to commit**; who does what: 3/5 (said the agent code skips the refund: it's
  Step; forgot RunWorker finds the run).

### 2.2 Step keys — `35e86ca`

- **Claude built:** Step creates `run<id>-step<position>` and hands it to the work function
  as a second argument.
- **What I asked / said:** "So 2.2 is idempotency from our engine to the outside world, and
  2.1 was from the shop to our engine?" ✅ (roles swap: we're the client now).
- **Pushback that changed how we work:** Claude asked me to predict a test's output without
  telling me what the test does. I said I couldn't predict code I hadn't seen. Since then
  every "predict, then run" starts with a plain-words timeline of the test.
- **New to me:** a key must be built only from things every re-execution agrees on (run id +
  position): a random id or a timestamp is new after the crash, so useless.
- **Tested / demoed:** on a clean database, a test crashes **inside** the refund step and
  re-executes: keys logged `[run1-step2 run1-step2 run2-step2]`.
- **Quiz:**
  1. Position, not name, in the key ✅ (a loop of 3 `send_email` would share one key and the
     provider would drop emails 2 and 3). This was the "position vs name" weak spot, due
     that day → moved up to L2.
  2. **I found a real hole in the design** ✅: the run crashed inside the refund (Stripe done,
     nothing saved), then new code inserts `fraud_check` before the refund → fraud_check
     takes position 2, the refund becomes step 3 → new key `run42-step3` → Stripe refunds
     again. My insight: "the name check only works if the changed step was saved."
  3. Who builds and who sends the key: ❌ no idea (Step builds it; the work function sends it).
- **Follow-ups:** I understood versioning but not "save the intent first"; after the
  explanation I asked whether it breaks our append-only rule, and guessed myself that
  StepStarted and StepCompleted would be separate rows ✅.

### 2.3 Fake Stripe that remembers keys — `5368757`

- **Claude built:** `internal/fakestripe`, a stand-in for "another company's database" with
  its own table: same key → the first refund comes back and no money moves; same key with a
  different amount → error; `RefundCount` = the bank statement.
- **Prediction:** I predicted re_9, re_9, error, re_10 and got **re_12**. I asked why → an
  INSERT takes its id before the conflict check, and skipped inserts burn their number
  forever. I asked "was 12 handed out while 10 was in use?" → no, nothing was waiting;
  10 and 11 were simply gone.
- **New to me:** Postgres ids are unique and increasing but **not gap-free** (never count
  with ids); money is stored in whole cents; Stripe forgets keys after about 24 hours.
- **Quiz:**
  1. "Should the fake join our transaction?" I didn't understand the question. After two
     explanations I said the question was **overdo**: we don't know Stripe's internals and
     the fake is a test detail. Agreed: from then on quizzes ask about the contract the
     engine relies on, not how a fake is built.
  2. A key that expired (run resumed 3 days later) ⚠️: I saw the second refund; my fix ("retry
     within 24h") can't be guaranteed when every worker is down.
  3. Same key, different amount ✅ (one step, one key, two refunds).

### 2.4 The refund step sends its key — `8ddad0f`

- **Claude built:** the refund work calls `stripe.Refund(ctx, key, order, 5000)` and returns
  Stripe's id; Resume keeps the run's input (from `RunStarted`) so the agent knows the order;
  a demo flag `--crash-inside refund`.
- **What I asked:** "Did we already add the intent feature? You mentioned RunStarted." → no:
  RunStarted is the run's starting data, written once by StartRun. I asked for a very short
  explanation (got a 6-line version).
- **Tested / demoed:** on a clean database: `start 777` → `run 1 --crash-inside refund` → `run 1`.
  Stripe was called twice; `fake_stripe_refunds` ended with **one row** (`run1-step2`), and the
  run completed with 5 events.
- **Quiz:**
  1. Called twice vs refunded twice ✅, and I added that our worker can't even tell a fresh
     refund from a replayed answer.
  2. Crash inside the email step when the provider has no keys ✅ (no key = no way to tell a
     repeat from a new email).
  3. "Put the Stripe call and the save in one transaction" ⚠️. I then explained it in my own
     words: in our demo the refund *is* an insert, so a transaction looks like it protects
     both. Correction: the problem isn't a delay, it's a **different database**; our rollback
     only reaches our rows.

### 2.5 Chaos test v1 — `a5c8d1b`

- **Claude built:** a test that builds the real worker program, creates 10 refund runs, then
  starts the worker and **kills the process** after a random 150–600 ms, again and again,
  until all runs are finished. It then checks the invariants: every run completed, money
  moved **exactly once** per order, every diary is exactly `decide → refund → email`. The
  worker got three environment settings (step length, poll speed, agent name) so the test can
  speed it up and keep it away from other runs.
- **What the first version taught us:** it passed, but with only 8 kills and Stripe called
  exactly 5 times for 5 runs: **no kill ever landed in the dangerous moment.** The only delay
  was *before* each outside call, and the gap after it was a few milliseconds. Fix: model a
  real network call's way back (the refund already happened while the reply travels). After
  that, kills hit the dangerous window regularly.
- **Results (typical):** 10–13 kills per test · Stripe called 11–14 times · money moved **10**
  times for 10 runs · all invariants hold.
- **Proof the test can fail:** Claude briefly made the step key random (as if we'd used a
  UUID). The chaos test failed: two runs were refunded twice. The key was restored.
- **A case the test found that we had not covered:** emails were sent **11 times for 10 runs**.
  A kill after an email went out but before the step was saved made the email go out again;
  the email provider has no keys. The test reports this number but doesn't fail on it yet.
- **My prediction** ✅: Stripe called more than 10 (a crash can land before StepCompleted is
  saved), money moved exactly 10 (the key), emails more than 10 (no key). Refinement: "more
  than" is usual, not guaranteed. My own run showed it: 17 kills · Stripe 11 · money 10 ·
  emails **10** (no kill happened to land after an email that time).
- **Quiz:**
  1. Why the first version proved nothing ✅ (kills missed the sensitive part). Sharpened: the
     kills landed mostly in the wait *before* outside calls; a chaos test must be able to hit
     the dangerous window, check invariants, and be seen failing once.
  2. Kill every 10 ms ⚠️: I said it becomes fixed instead of random. Missed the bigger effect:
     the worker never gets past startup, nothing is done, the calm worker finishes everything,
     and the test is green while testing nothing.
  3. Key expired over a weekend ✅: before redoing the step, look at the recorded intent (when it
     was first attempted); if the key may have expired, stop and bring in a human (or another
     way to check if the refund happened), because the same key would now count as new.

### 2.6 Outbox write — `0ccc117`

- **Before the code, my questions:**
  - "A stale worker's outbox row is rolled back because of the select-first-insert-later?" ❌
    → no SELECT at all: its INSERT of the event hits the unique `(run_id, seq)` key, and the
    rollback takes the outbox row with it (the row "rides along" in the same transaction).
  - "So the step's work is now writing down what has to be done, all or nothing?" ✅
  - "Is this used in real systems?" → yes, the transactional outbox (order + "OrderCreated" in
    one transaction, a relay publishes to Kafka/RabbitMQ).
  - **I found the outbox's honest limit myself:** "but the service that sends from the table can
    crash after sending and before recording it?" → yes: delivery is at-least-once. What the
    outbox buys: duplicates only from that one place, never from run replays or stale
    workers, plus a stable id the receiver can use to ignore repeats.
  - "So Kafka and the rest use the same idempotency idea, and we're a service too?" ✅ every
    arrow needs one side that remembers ids: we remember the shop's keys, Stripe remembers ours.
- **Claude built:** an `outbox` table (migration 003); `store.EnqueueOutbox`, which only accepts
  a transaction; `engine.Enqueue`, a new kind of step: outbox row + StepCompleted in one
  transaction; the refund agent's email step now queues instead of sending; the chaos test
  gained a real invariant, **exactly one outbox row per run**, replacing the email count.
- **New to me:** the transactional outbox pattern; why one transaction works here but not for
  Stripe; the "ride-along" rollback; idempotent consumers / inbox pattern; decoupling the run
  from the email provider.
- **Tested / demoed:** a test with two workers loading the same diary: A enqueues, stale B is
  refused with ErrConflict (outbox still 1 row), a replay returns the old row id (still 1 row).
  My predictions: 1 row throughout, B gets ErrConflict because of the composite key, the replay
  gets the old id ✅ all three. Chaos: 10 runs → exactly 10 emails queued, Stripe called 11 times,
  money moved 10.
- **Quiz:**
  1. Why one transaction works for outbox + save but not for Stripe + save ✅ (Stripe's refund is in
     another database; the outbox row is ours, only a to-do item for someone else).
  2. The sender down for a day ✅: runs still complete, customers just get emails late; in the old
     design the run would stay running and be retried every pass until the provider came back.
  3. Who does what ⚠️: said Step starts the transaction and Enqueue commits it. Step isn't involved;
     `engine.Enqueue` begins **and** commits (whoever opens a transaction commits it), and
     `store.EnqueueOutbox` only writes the row inside it.

### 2.7 Outbox sender — `c4bb7f5`

- **Before the code, my question:** "Two senders both deliver = two updates of `sent_at`?" → yes,
  but the harm happened earlier: both deliveries go out **before** either update, and a
  conditional update can't undo the second email.
- **Claude built:** `sent_at` on the outbox (migration 004); a fake mailbox that keeps every
  delivery, repeats included; `SendPending` (deliver each unsent row, **then** mark it sent) and
  `RunSender`, a loop started as a goroutine inside the worker program; a pause after delivery
  so kills can land between "delivered" and "marked".
- **First real numbers:** chaos run → 10 emails queued, 10 marked sent, **12 delivered**, 0 lost.
- **New to me:** deliver-then-mark = at-least-once, mark-then-deliver = at-most-once and the
  choice is a business one; head-of-line blocking; a repeat keeps the same message id.
- **Asked by me:** that every chunk's case-study entry is written as we go, and that the DB is
  cleared before every demo, with a note on what data the demo needs.
- **Prediction (sender test: crash after delivering "first", then two normal passes):** passes
  ✅ (first delivered twice, second once, pass 3 delivers nothing). Message id ❌: I said the
  repeat gets a new id. It's the same outbox row re-read, so the same message id; only the
  mailbox's own row is new.
- **Quiz:**
  1. "Mark first, a lost email doesn't matter" ⚠️: I said it depends on the requirement, without
     examples (lost marketing email = fine; lost password reset = not).
  2. Provider down for an hour with 50 queued ⚠️: I said failed rows are retried every pass, but
     missed that the pass stops at the first failure, so the other 49 are never tried, and one
     bad email would block the queue forever.
  3. Removing the pause after delivery ✅: kills would almost never land between delivery and
     marking, duplicates would drop to ~0, and the test would stop testing the sensitive part.

### 2.8 Chaos test v2 — `7d57f8c`

- **Before the code, my questions:**
  - "Does this test check that emails are sent or not?" → before 2.8, no: it stopped when the runs
    finished and only checked the queued row; the 10/10/12 numbers in 2.7 came from a query run by
    hand afterwards.
  - "Isn't the test useless, since real emails depend on the provider? If it's down for hours,
    the test fails." → the test uses the fake mailbox in our own Postgres and checks **our**
    promise, not the provider's uptime; a test that depends on a real external service is flaky.
    Provider outages are tested by making the fake fail on purpose (fault injection) and are
    watched in production.
- **Claude built:** the chaos test now runs until runs are completed **and** every email is marked
  sent, and checks two new invariants: **no email lost** (the outbox id saved in each run's diary
  arrived at least once) and **no ghost emails** (every delivered email belongs to a saved step).
  Duplicates are logged.
- **Proof the test can fail:** Claude planted the bug from my 2.7 quiz, *mark first, then deliver*.
  The first attempt wouldn't have caught it: the gap between marking and delivering was only
  milliseconds (my own 2.7 quiz answer, again). After modelling the request's travel time *to* the
  provider too, the test failed **3 runs out of 3**, with 1–2 emails per run "marked sent but never
  arrived". Restored afterwards.
- **Results (typical):** 10 queued → 10–11 delivered, 0 lost, 0 ghosts; money moved exactly 10.
- **I asked for scenarios** for "why the diary's id instead of 'any email for this order'" and "what
  a ghost email is", then for a shorter one. Then: "but a ghost can never happen, because both rows
  are in one transaction?" ✅ → so why test it: tests protect promises against future changes,
  and a test seen failing is evidence, reasoning is only belief.
- **Prediction** ✅: a message id can't appear 0 times (that fails the test); 1 or more is allowed.
- **New to me:** lost vs ghost; why per-order checks hide losses; fault injection; that tests
  should also guard guarantees we believe are solid.
- **Quiz:**
  1. Why the saved id ✅ (a customer can have several refunds; duplicates of one email would count a
     missing one as sent).
  2. Enqueue split into two separate saves ✅: a crash after the outbox row → the replay queues another
     → the "no ghost" check fails; the customer gets two different emails.
  3. One broken email at the front of the queue ✅: the pass stops on it every time, so everything
     behind it is never sent (a "poison" message, i.e. head-of-line blocking).

## End-of-stage review (2026-12-10)

Six mixed questions on stages 1 and 2, answered after rereading a numbered list of everything
covered. Result: **3 fully correct, 3 partly.**

1. **Who does what** ⚠️ 4 of 5 roles right (Resume, Step, Enqueue, FinishRun). I said Execute
   notices the unfinished run; it's RunWorker. My best result on this topic so far.
2. **"Skip the keys, call Stripe inside our transaction"** ⚠️ I explained why it fails (Stripe's
   database is separate, so a rollback can't reach the refund). I missed the last step, the
   replay refunding again, and said both should move outside the transaction. Only the key
   closes the gap.
3. **Sender crash + mark-first** ✅ Right on the repeat, and on the choice: never mark-first for
   a password reset, fine for a newsletter. Missing detail: the resend carries the same id.
4. **A random number outside a Step** ✅ I found the mismatch on replay, saw that sometimes
   nothing goes wrong, and gave the fix (reuse the first run's number: "a real replay, not a
   redo"). Added in the grading: the roll must be saved even when it says "no check". Otherwise
   a crash inside the refund plus a different roll moves the refund to another position → a new
   key → a second refund, and the name check sees nothing.
5. **Unique `(run_id, seq)` instead of a lock** ⚠️ I explained what it protects (no duplicate
   step in the diary), not what it doesn't (both workers have already done the step) or when
   locking first is better.
6. **"Why should I believe your green test?"** ✅ Kills landing during outside calls, modelled
   network delay, and removing the key to watch the test catch double refunds.

## Cases covered

- A shop retry after a lost reply → same run, not a second one (2.1).
- Several retries of the same request at the same instant → one run (2.1).
- A key reused for a different request → refused with an error instead of hidden (2.1b).
- A crash after Stripe refunded but before the step was saved → Stripe recognises the key, no
  second refund (2.2–2.4).
- A stale worker repeating the refund step → it sends the same key, so no second refund (2.2–2.4).
- Random real process kills at any moment → every run completes, money moves exactly once per
  order (2.5).
- Run replays, crashes and stale workers can no longer repeat the email: exactly one "send this
  email" row per run, checked by the chaos test (2.6).
- Queued emails are delivered, and a crash can't lose one: at worst it's delivered twice, with
  the same message id (2.7).
- Under random real kills across the whole pipeline: every email arrives at least once and no
  email is ever delivered that the diary didn't ask for, checked by the chaos test (2.8).

## Cases still open at the end of stage 2

- **Duplicate emails from the sender:** a crash between delivering and marking sent delivers it
  again; our fake mailbox (like many providers) doesn't drop repeats (spotted by me before 2.6;
  measured in 2.7: 12 deliveries for 10 emails).
- **One bad email blocks the whole queue:** the sender stops each pass at the first failed
  delivery.
- **Two senders** would deliver the same row twice.
- **Nobody notices** a sender that's down: emails silently pile up.
- **Deploying new code mid-run** that inserts a step before an unsaved one shifts positions →
  a new key → a second refund; the name check can't see it (found by me in the 2.2 quiz).
- **Expired keys:** a run resumed more than ~24 hours after crashing inside the refund sends a
  key Stripe has forgotten → a second refund.
- **Our own migrations race** when several processes start at the same time (found by the
  test suite in 2.1).
- **Several workers** would still pick the same run: duplicated LLM calls and wasted work.
- **Repeated LLM calls after a crash** still cost money: the key protects Stripe, not the LLM bill.
- **An unsaved random choice** that differs on replay can move the refund to another position → a
  new key → a second refund (worked out from the stage review).

## Weak areas: what I misunderstood → what made it click

- **Who does what (StartRun / RunWorker / Execute / Resume / Step / FinishRun).** Partly wrong
  4 times and once "no idea". I kept giving Resume or the agent code the job of skipping steps,
  and FinishRun the job of deciding. Helped by: the text diagram, the hook "Resume = Read,
  Step = Skip-or-do", and the 3-level picture (Execute → agent code → Step → work).
  **Still at L0**, but 4 of 5 roles right in the stage review.
- **Check-then-act race.** I didn't see how a duplicate could happen if the DB "writes
  immediately". Clicked with the two-trips timeline and "the gap lasts until COMMIT".
- **"No row" from an INSERT.** I read it as "safe to insert". Clicked when shown the same
  words meaning opposite things for a SELECT and for our INSERT.
- **Why refuse instead of guess (reused key).** I first only blamed the shop. Clicked when
  linked to the stage 1 rule "stop instead of guessing" (ErrNonDeterminism).
- **Key expiry.** My fix assumed a retry can always happen in time. Clicked in 2.5: use the
  attempt's timestamp (intent-first) and stop for a human when the key may have expired.
- **Chaos kill timing.** Thought 10 ms kills only remove randomness; the real problem is that
  nothing gets done between kills.
- **Message id on a repeat.** Thought a resend gets a new id; it re-reads the same outbox row.
- **Head-of-line blocking.** Saw the retry, missed that one failure stops the whole pass.
- **Stale worker refusal.** Thought it worked by "select first, insert later"; it's the unique
  `(run_id, seq)` key refusing the INSERT, and the rollback taking the outbox row along.
- **Our transaction can't undo the outside world.** I first framed it as a timing problem
  ("a delay before the insert"); clicked as a **place** problem: Stripe's refund lives in
  Stripe's database. In the stage review I had the place right but the wrong fix (move both
  outside the transaction); the key is what makes the repeat safe.
- **Cost of optimistic concurrency.** I keep describing the clean diary and forget the wasted or
  repeated real-world work. Back to L0 after the stage review.

## Strong areas

- Worked out on my own that the status check is only a snapshot and that a stale worker is
  caught only at its first save.
- My quiz answer on a reused key exposed a real gap → a new chunk (2.1b).
- Built the key-clash table myself.
- Found a real design hole: a deploy mid-run shifts unsaved step positions and the name check
  can't see it.
- Linked 2.1 and 2.2 as the same idea with the roles swapped.
- Guessed that intent-first stays append-only (two rows, not an update).
- Noticed our worker can't tell a fresh refund from a replayed answer.
- Predicted all three chaos numbers (Stripe calls, money moved, emails) with the right reasons.
- Explained exactly why the chaos test needs the pause after delivery (2.7 Q3).
- Questioned whether a test that depends on a real provider would be useful (it wouldn't: flaky).
- 2.8 quiz: 3 out of 3.
- Can defend the chaos test in interview style, including how I know it catches the bug.
- Picks a delivery guarantee per message from the business need (reset email vs newsletter).
- Spotted the outbox's own weak point (the deliverer crashing between send and record) before it was built.
- Pushed back twice in ways that improved the process: on predicting tests I hadn't been
  shown, and on a quiz that was really about a fake's internals.

## Key design decisions

- `INSERT … ON CONFLICT DO NOTHING` instead of SELECT-then-INSERT (no race window).
- The caller chooses the run key instead of us matching on the input (two genuine refunds on
  one order look identical).
- A retry gets the existing run id, not an error; a key reused with a different request gets
  an error, not a guess.
- The key is required, not optional.
- Step key = run id + position: not random (must survive the crash), not the name (loops).
- Emails go through a transactional outbox: the request to send is saved with the step's event,
  and a separate sender delivers it.
- The sender delivers, then marks (at-least-once): a repeated email beats a lost one for this agent.
- A fake Stripe with its own table and its own queries, never inside our transaction (a fake
  must not be safer than reality); a table rather than an HTTP server, so it survives kills.
- In-step crashes simulated by failing the step in unit tests; real process kills only in the
  chaos test.
- The chaos test models a network reply's travel time, or the dangerous moment is almost
  never hit.

## How the way of working changed during the stage

- Every "predict, then run" now starts with a plain-words description of what the test does.
- Clean database (`TRUNCATE … RESTART IDENTITY`) before demos, so ids start at 1 and every row
  can be followed in DBeaver.
- After grading, Claude stops and asks me to reply "next" instead of starting the next chunk,
  because I often have follow-ups.
- Quizzes ask about the contract the engine relies on, not about how a test fake is built.
- From 2.7: the case study is updated after every chunk, and the DB is cleared before every demo.
- When I stop mid-chunk, Claude leaves a note so the next session starts by sending me back to
  the message I didn't read.
