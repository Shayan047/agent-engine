# Stage 3 — Multiple workers (record)

Raw material for the final case study. Started 2026-12-10. Written from both sides: what Claude
built and explained, and what I (Shayan) asked, got wrong, pushed back on and worked out myself.

## Goal

Only one worker may run today. Start two and both see the same list of unfinished runs, both
pick run 1, both pay for the LLM call and both call Stripe. The idempotency key stops the money
moving twice, but the work is done twice, so a second worker adds cost and no speed. Stage 3:
several workers share the runs, each run belongs to one worker, and when a worker dies another
one takes over.

## How the stage started

- **Plan:** Claude listed 9 chunks (3.1–3.9): migration lock, claim a run, leases, worker uses
  claims, heartbeats, stop when the lease is lost, fencing tokens, safe senders, chaos with 3
  workers. I went ahead with it; fencing tokens (3.7) made no sense to me yet, so we agreed to
  explain them when we get there.
- **Warm-up:** skipped, I had just finished the 6-question stage 2 review.

## Chunk by chunk

### 3.1 Migration lock — `dfd91a4`

- **Claude built:** `Migrate` takes one connection, asks Postgres for an advisory lock (number
  727001, a constant in the code), checks and applies the files, unlocks. The two fake services
  create their own tables at startup, so they take the same lock.
- **What I asked:**
  - For the old race again, from the winner's and the loser's point of view.
  - "So the losers get errors and then they don't restart?" → right, the process ends and
    nothing in our setup starts it again.
  - "How does it wait? How do we lock?" → Postgres simply doesn't answer the query yet; the
    connection sleeps in a queue, there's no asking in a loop.
  - "Is the lock inside the DB, so all connections wait?" (worked out myself) ✅. Correction: we
    don't *generate* the number, it's a constant; different numbers would be different locks.
  - "A holds 727 and B does something in the DB: is B stopped?" → only if B asks for 727 too.
  - "And if both add a table, column or row at once?" → only when the changes clash (same row,
    same unique key, same table); then B waits for A's whole transaction.
  - "I thought one worker was responsible for all migrations?" → no, every worker calls
    `Migrate` at every start; the first to get the lock finds work, the others find none.
- **New to me:** advisory locks, and how they differ from the automatic row/table locks; a lock
  belongs to a connection; the fakes create their own tables because they play other companies.
- **Tested / demoed:**
  - Five workers migrate an empty area at the same moment: 5 started, 4 files, 4 recorded.
  - Lock removed on purpose: 4 of 5 workers died, 3 times out of 3, already on
    `CREATE TABLE IF NOT EXISTS` ("if not exists" is itself a check-then-act).
  - Five real worker programs started together on an empty database: all five came up. The full
    suite passes there with packages in parallel, so `-p 1` is gone from the README.
- **Predictions:** 3 of 3 right: all five start; the order is luck; one runs the files, the
  others check and move on.
- **Quiz:**
  1. "Check first, lock only if not done" ⚠️. I saw the stale check and gave a correct fix (lock
     first, then check). Missed what happens: the lock still makes B wait, then B runs the file
     again on its old "no" and crashes. Smallest fix: check again after getting the lock.
  2. Holder killed vs frozen ✅. Killed: the lock is freed, 003 rolls back, B takes over; I worked
     out myself that 001 and 002 are safe because they had already committed. Frozen: B and C
     wait, with no idea how long.
  3. What the loser of an optimistic clash has already done ✅ (the LLM call and the refund call),
     and that locking first avoids the wasted work.

### 3.2 Claim a run — `4b9a0c8`

- **Claude built:** a `claimed_by` column on `runs` (migration 005) and `ClaimRun`: one SQL
  statement finds the oldest free run, locks it, writes the worker's name and returns it. Not
  used by the worker loop yet.
- **What I asked / said:**
  - Summed it up myself before the code: the row lock lasts milliseconds, so the column has to be
    written inside it, for whoever checks later ✅.
  - "Why does it need agent names?" → a worker without the invoice code would claim an invoice
    run and keep it from the worker that has the code.
  - "I thought we had a registry?" → yes, but each worker carries its own copy, compiled in; the
    database stores only the agent's name.
  - "So today it's always 20 claims, because we don't mimic crashes?" ✅ and the code couldn't
    handle them yet either: `claimed_by` is never emptied.
  - "With only 1 run, B waits, right?" → no, it gets "nothing to claim" at once.
- **New to me:** `FOR UPDATE`, `SKIP LOCKED`, and that a short lock and a lasting mark do two
  different jobs.
- **Tested / demoed:**
  - 5 workers, 20 runs: 20 claims, split unevenly (3, 9, 2, 3, 3 in my run).
  - One row locked halfway through a claim: the other worker takes the next run in 0.04 s.
  - Broken on purpose: without `FOR UPDATE SKIP LOCKED`, 50 claims for 20 runs, some claimed 4
    times. With `FOR UPDATE` alone, no double claims, but the second worker waits (test gave up
    after 3 s).
- **Predictions:** the split depends on luck ✅; more claims without the lock ✅; B waits for the
  locked row ❌ (it skips it).
- **Quiz:**
  1. "Keep the row lock for the whole run instead of a column" ❌. I found the idea sensible, and
     asked a fair question back: isn't the run just as reserved with the column? Yes, but a lock
     needs an open transaction the whole time. Claude checked it on our tables: while one
     connection holds the run's row lock, saving a step from another one blocks.
  2. A crashes and restarts with the same name ⚠️. I reasoned through both cases but didn't
     decide. A doesn't get its run back: its own name isn't empty. Refund, no email, stuck.
  3. Sender crashes between delivering and marking ✅: same row, same message id, so the provider
     can drop the repeat.

### 3.3 Leases — `c4c1637`

- **Claude built:** a `lease_expires_at` column (migration 006, which also frees claims made
  before leases existed). `ClaimRun` takes a lease length; a run is free if it was never claimed
  **or** its lease has expired. Expiry is set and checked with Postgres's `now()`.
- **What I asked:** "Can't tell dead from slow: heartbeats fix that, right?" → mostly: slow yes;
  a frozen or cut-off worker looks exactly like a dead one, so it has to be made harmless when it
  wakes up (3.6, 3.7). Also asked whether "right away" meant before the lease ended (yes).
- **New to me:** a claim with a time limit; one clock (the database's) for everyone.
- **Tested / demoed:** A claims 1 run for 1 s and "crashes"; B asks at once → nothing; after the
  lease, 5 workers ask together → exactly 1 gets it. With the expiry check removed → 0 get it
  (test fails).
- **Predictions:** 3 of 3 right, and I explained why only one of the five gets it: the row lock
  makes them take turns, and the winner renews the lease inside it.
- **Paused** after the predictions (2026-12-10); the quiz was my warm-up when I came back
  (2026-12-14).
- **Quiz:**
  1. 5 s vs 10 min lease ⚠️. 10 min ✅ (a crashed worker's run waits 10 minutes). For 5 s I
     assumed heartbeats already existed; without them every 40 s LLM step outlives its lease and
     another worker takes over mid-step.
  2. Lease expires while A is still in a 40 s LLM call ✅: B claims and redoes the LLM step, A
     saves first at second 40, B's later save is refused. I added myself that in the refund step
     this means a second Stripe call: harmless thanks to the key, but wasted work.
  3. Transaction around the Stripe call, crash before commit ✅ (this time to the end): the next
     worker calls Stripe again; no key → 2 refunds, key → 1.

### 3.4 Worker uses claims — `137b948`

- **Claude built:** the worker loop claims one run, executes it and releases it, then claims
  the next at once; with nothing to claim it waits 1 s. `ReleaseRun` ends the lease, but only if
  the run is still this worker's. After a temporary error the release keeps the run out for one
  poll interval. Workers are named `host-pid`; the lease length comes from `LEASE` (30 s).
- **What I asked:**
  - "I'm confused what we did in this chunk" → explained again in a few lines: before, every
    worker listed all running runs and did them all; now each worker reserves one first.
  - Why every email arrived twice in the demo → each worker program has its own email sender,
    and the senders don't claim yet; both see the email as unsent and both deliver it (3.8).
  - "How can a worker do 2 jobs at once?" → `go RunSender(...)` starts the sender as a
    goroutine, then `RunWorker` runs in the foreground; the outbox table is their only link.
  - "Are they working simultaneously, or is it concurrency? Does one only work when the other
    sleeps?" → both: Go runs goroutines on all cores, but here both mostly wait for the database
    or a timer, which costs no CPU. Unlike asyncio, neither has to wait for the other to sleep.
- **New to me:** a release that only the current owner can make; starvation (one broken run
  grabbed again and again); concurrency vs parallelism.
- **Tested / demoed:**
  - Test: two workers, 6 runs → split 3 and 3, every run's work done exactly once.
  - Test: A's lease expires, B takes the run, A's late release must not let C in.
  - Broken on purpose: release without the "still mine" check → C claimed B's run (test fails).
    Claim ignoring existing claims → all 6 runs done twice (test fails).
  - Chaos test with the new loop: 10 kills, 10 runs, Stripe called 12 times, money moved 10
    times, emails queued 10, delivered 12.
  - My demo, two worker terminals, 4 runs: they alternated between the two workers and all four
    were done in about 12 s. Run 5 finished before my Ctrl+C landed. Every one of the 5 emails
    was delivered twice (two senders).
  - Slower rerun (25 s lease, 5 s steps), Ctrl+C during "calling Stripe": the other worker
    took over only when the lease ran out, and redid only Stripe and the email. "Decide" came
    from the diary.
- **Predictions:** 2 runs each in about half the time ✅. Takeover "1 s after the crash" ❌: it
  comes when the lease expires; I corrected it myself after the slow rerun. Redoes only the
  steps after decide ✅. After the release, I guessed `claimed_by` = B and the lease empty ⚠️:
  the name stays, the lease is set to the release time.
- **Quiz:**
  1. Pause after an error vs `ORDER BY random()` ✅: random can still pick the broken run by luck
     and loses oldest-first; the pause keeps the order and keeps the broken run out.
  2. Release fails because Postgres restarts ✅: not stuck, it's like a crash; the lease expires
     and another worker takes over.
  3. Review, SKIP LOCKED vs plain FOR UPDATE ⚠️. (a) ✅ D gets nothing at once and asks again in
     1 s. (b) right that D waits, wrong that it then takes the claimed run a second time:
     Postgres re-checks the row after the wait and D moves on. Claude checked it on our
     Postgres: D waited about 1.5 s and got run 2, never run 1.
- **Follow-up I asked:** "Is it a re-check, or just a check that happens after the row was
  freed?" → a real second check: the first one picked run 1 (that's why D waited), the second
  one, after the wait, looks at the new version of the row.

### 3.5 Heartbeats — `c579a77`

- **Claude built:** `ExtendLease` (pushes the lease forward, only if the run is still ours) and a
  heartbeat goroutine per run that calls it every Lease/3. The worker starts it before
  `Execute`, stops it afterwards, waits until it has really ended, then releases.
- **What I asked:**
  - "Does the heartbeat work the same way as one worker doing two jobs?" → yes, the same `go`
    idea, but it lives for one run, while the email sender lives as long as the program.
  - "How does the heartbeat know A crashed? How is it all connected? Draw me a visual." → it
    doesn't know: it lives inside A and dies with it, so the beats just stop and the lease runs
    out. A and B never talk; the only link is the `runs` row. Claude drew the three lanes of
    one worker program above the `runs` row.
  - "What do you mean by really ended?" → `stop` is only a signal; a beat already on its way to
    Postgres could land after the release and lock the run for 30 s more. The first table didn't
    help me; told as a story ("the last message to arrive wins") it clicked.
- **New to me:** `time.Ticker`; stopping one goroutine with its own child ctx; a channel closed
  as a "finished" signal.
- **Tested / demoed:**
  - One step of 1 s with a 300 ms lease, two workers: only worker A ever ran the step.
  - Heartbeat turned off on purpose: B took over and the step ran twice (test fails).
  - The owner's heartbeat returns true, another worker's returns false and changes nothing.
- **Predictions:** 3 of 3 right: only the first claimer runs it; about 10 beats; one failed
  beat doesn't lose the run unless Postgres stays slow for a whole lease.
- **Quiz:**
  1. Extend the lease after each step instead of a heartbeat ✅: a 40 s Stripe call outlives a
     30 s lease; a longer lease makes takeover after a crash slow again.
  2. Stripe call hangs forever, heartbeats keep going ✅: run stuck forever, nobody takes over; a
     heartbeat proves the worker is alive, not that the work moves.
  3. Review, hold the row lock for the whole run ✅ (a 3.2 weak spot): a busy connection per
     run, and steps can't be committed, so a crash leaves an empty diary.

### 3.6 Stop when the lease is lost — `fef0d2d`

- **Claude built:** each run executes under its own run ctx, a child of the worker's ctx. The
  heartbeat is handed that run's cancel function and calls it when a beat finds the run belongs
  to someone else. `Step` checks the ctx before starting a live step. `work` recognises "my run
  was cancelled but Ctrl+C wasn't pressed" and logs that the run belongs to another worker now.
- **What I asked:**
  - "What is ctx? And isn't the heartbeat a child ctx too?" → a stop button passed down; yes,
    both the run ctx and the heartbeat ctx are children of the worker ctx. New: the heartbeat is
    handed its sibling's button.
  - "Why mention that cancel is a request, not a kill?" → a refund already sent to Stripe can't
    be unsent; stop means "start nothing new, save nothing", not "undo".
  - "The heartbeat presses run 7's button, but what about itself?" → it simply returns; a
    button is only needed to stop someone else.
  - Paused after the predictions (2026-12-14); the quiz was my warm-up the next day.
- **Tested / demoed:**
  - A "freezes" inside the first step while the test hands the run to B: A's first step isn't
    saved, the refund step never runs, the run stays B's.
  - Broken on purpose (no button press): A noticed it lost the run, but ran the refund, saved
    steps #2 and #3 and marked the run completed while B owned it.
- **Predictions:**
  1. The log lines ✅, except the middle one: "lost the lease" comes from the heartbeat.
  2. Decide not saved by A ✅, but my reason was "it got approve". Actually its save was
     refused because the button was already pressed.
  3. "The refund runs once" ❌ for the test, which only pretends B exists, so it ran 0 times.
     For a real B my answer was right. I pictured a real B taking over, and the test
     description hadn't said B was faked.
- **Quiz:**
  1. Cancel the worker's ctx instead of a run ctx ✅: the whole worker shuts down and stays
     down; a run ctx stops one run and the worker takes the next.
  2. A saves step #2 in the gap, before its next beat ✅ (first graded ⚠️, a misread on Claude's
     side). Right: A's save wins, B's is refused by
     `(run_id, seq)`, and B's Stripe repeat is harmless. I meant that the run finishes later when
     it's claimed again and goes through the diary from the top again (replay: #1 and #2 are only
     read, the email runs live). Claude first read "from the start" as "redone". What is really wrong: a worker that no longer owns the run
     wrote the diary (→ 3.7).
  - Follow-up I asked: "If A's approve is saved, won't B skip the LLM call?" → yes; the problem
    is a race where both are on the same step and neither has saved: the stale worker's answer
    can win, and the owner's is thrown away.
  3. Review, why plain `FOR UPDATE` doesn't go stale but "check, then lock" did ✅ (two weak
     spots answered together): Postgres checks again after the wait; our migration code didn't.
- **Found while committing:** the fake Stripe test failed once ("money moved 2 times"), while
  3 full runs right after it passed. Cause: tests pick "unique" order ids from the clock, and
  this Windows clock only moves every ~0.5 ms (measured). Two test programs starting in the same
  half millisecond get the same order id and count each other's refunds. Old flaky test, not
  from 3.6.
  I asked how the clock fits in when Postgres auto-increments ids → those are run ids; the
  order id is the shop's number, which tests have to make up. Fixed: tests take order ids from a
  Postgres sequence (`testutil.UniqueID`); 3 full runs green.

### Flaky test fix — `b9a846c`

- Tests made up order ids from the clock; this Windows clock only jumps every ~0.5 ms, so two
  test programs got the same order. Now they take a number from a Postgres sequence
  (`testutil.UniqueID`). I asked for a scenario first, and whether real life has the same
  problem (no: the shop numbers its orders; but "now" is never a unique id).

### 3.7 Fencing tokens — `c661324`

- **Claude built:** a `fence` counter on `runs` (migration 007). Every claim adds 1 and hands
  out the new number. `AppendEvent` inserts only if the run's fence still equals the writer's
  token, checked inside the same `INSERT … SELECT … FOR SHARE`; otherwise nothing is written
  and it returns `ErrFenced`. The token travels claim → `Execute` → `Run` → every save, so step
  saves, outbox steps and finishing the run are all fenced. The worker treats `ErrFenced` like a
  lost lease.
- **What I asked:**
  - Before 3.7: "If A's approve was saved, won't B skip the LLM call?" → yes; the danger is a race
    on the same step where the stale worker saves first.
  - "What is one type name?" (`runID, fence int64`) → shorthand for two `int64` parameters.
  - "A run finished at token 3, a new run is claimed: token 1 or 4?" → 1: the counter belongs to
    each run.
- **Tested / demoed:**
  - Before coding, the SQL was tried on Postgres with a claim at the same moment: A's save waited
    for B's claim, re-checked the fence and inserted nothing.
  - A claims (token 1), freezes, B claims (token 2): A's save → `ErrFenced`; B's save of the same
    step #2 goes in; "approve" is stored.
  - Broken on purpose (fence check removed): A's stale save was accepted (test fails).
- **Predictions:** tokens 0 and 1 ⚠️ (1 and 2: a claim adds 1 first, 0 = never claimed; "B = A
  + 1" was right); A refused, B accepted ✅; "approve" stored, and in 3.6 A's "deny" would have
  won ✅.
- **Quiz:**
  1. Fence vs `claimed_by = me` ⚠️: I saw that the same worker getting the run back is the
     problem but couldn't build the case; with one worker per name, the name check does work.
     The case: a restarted Kubernetes pod keeps its name while the old copy is cut off but alive.
  2. A frozen inside the Stripe call ⚠️: said the fence stops A's refund. It stops A's SAVE; the
     refund request had already gone out, and the key makes it count once. Then said it right:
     fencing doesn't stop the request from being sent again.
  3. Review, who does what for a temporary email error ⚠️: Step → Execute keeps it running ✅;
     left out that `work` releases with a pause, and that `ClaimRun` finds the run again and
     replay skips decide and refund.

### 3.8 Safe senders — `2d3b8f4`

- **Claude built:** a `claimed_until` column on `outbox` (migration 008) and `ClaimOutbox`, which
  claims up to 50 unsent, unclaimed rows in one statement (`FOR UPDATE SKIP LOCKED`) for LEASE.
  `SendPending` claims instead of just reading; deliver-then-mark is unchanged.
- **What I asked:**
  - "Will we add heartbeats here too?" → no: a pass takes milliseconds to seconds, far below the
    30 s claim, so a fixed claim is enough (the 3.3 rule). No fence either: a duplicate email is
    limited and carries a message id.
  - Worked out myself that a pass slower than the claim makes some emails go out twice, but not
    once per worker ✅; Claude added that only the not-yet-marked tail is at risk.
- **Tested / demoed:**
  - Two senders, 20 emails, started together: one sender claimed all 20 (batch of 50), each
    delivered once.
  - Broken on purpose (claims ignored): both delivered all 20, every email twice, like my 3.4 demo.
  - Chaos test: 7 kills, 10 runs, money moved 10 times, 11 deliveries for 10 emails (1 expected
    crash-repeat, no two-sender duplicates).
- **Predictions:** 20/0 split ✅, but I said the other sender "waits and then re-checks" ⚠️: that's
  plain FOR UPDATE; SKIP LOCKED skips at once (a weak spot coming back). Later passes find
  nothing ✅. A crashed claimer's emails go out when `claimed_until < now()` ✅.
- **Quiz:**
  1. One dedicated sender instead of claims ✅: simpler, but a single point of failure (crash →
     emails wait, freeze → delayed). Missed: it still repeats on a crash between deliver and mark.
  2. Provider down for 5 minutes ⚠️: nothing lost ✅, but I said the 49 untried emails are retried
     next pass. They stay claimed until the claim expires, so they wait up to 30 s longer than
     the outage.
  3. Review, a claim blocks its own owner ✅ (a 3.2 weak spot): the restarted `worker-a` isn't
     NULL, so it never gets run 1 back; "stuck" rather than "lost", the diary is intact.

### 3.9 Chaos with 3 workers — `4350924`

- **Claude built:** the chaos test runs a crew of 3 real worker programs over 30 refund runs.
  Every 150–600 ms a random one is killed and a replacement started; afterwards the crew finishes
  in peace. Same invariants, plus `duplicate emails ≤ kills`.
- **What came up:**
  - With 10 runs the crew finished in about a second and most kills hit idle workers (0–2
    takeovers): the stage 2 lesson again. Raised to 30 runs: 4–7 takeovers per run.
  - Before the chunk I asked how a pass works ("is a pass a retry?") → a pass is one round of the
    sender loop, every second, forever; a retry happens to happen in a later pass. And "after a
    claim expires, does A get the emails back?" → no memory of A: whoever's pass comes first.
- **Tested / demoed:**

  | Run | Kills | Takeovers | Stripe → money | Emails queued → delivered |
  |---|---|---|---|---|
  | Claude 1 | 11 | 7 | 30 → 30 | 30 → 31 |
  | Claude 2 | 7 | 4 | 32 → 30 | 30 → 30 |
  | Claude 3 | 9 | 6 | 30 → 30 | 30 → 30 |
  | Mine | 7 | 4 | 32 → 30 | 30 → 30 |
  | Broken (senders ignore claims) | 8 | 4 | 31 → 30 | 30 → 87: "57 duplicates for 8 kills" ❌ |

- **Predictions:** 3 of 3 right: money exactly 30, Stripe can be more (crash after the refund,
  before the save; the key makes the repeat harmless); at most one duplicate per kill, from a
  kill between deliver and mark; more claims than runs because killed workers' runs are claimed
  again.
- **Paused** after the predictions (2026-12-15); the quiz was my warm-up the next day.
- **Quiz:**
  1. `≤ kills` vs `== 0` ⚠️: right that the design is at-least-once; missed that `== 0` would be
     flaky and that the change making it pass is mark-first, which loses emails.
  2. Fence check deleted: would chaos catch it? ✅ No: a killed worker never writes again, so no
     stale writer exists; it needs a freeze, which Windows can't do simply.
  3. Review, SKIP LOCKED with two senders at once ✅ (a weak spot that came back in 3.8): B skips
     A's locked rows immediately and delivers nothing (or other rows if there are more).
- **Process slip (Claude):** twice a chunk was committed right after a test run whose FAIL was
  hidden by a shell pipe, both times because Docker wasn't running. The code was fine (re-run
  green afterwards); since then tests and commit are separate steps.

## End-of-stage review (2026-12-16)

Six mixed questions over the whole project:

1. Append-only events vs a `current_step` column ⚠️: said the worker would only know the current
   step. The bigger loss: replay needs each step's saved result, and a column has none.
2. Split `Enqueue` into two saves ✅: a crash between them leaves an email for a step the diary
   never saved (a ghost), and the "no ghost" invariant catches it. Not said: replay enqueues it
   again, so the customer gets two different emails the receiver can't recognise as repeats.
3. Network lost for 60 s in the middle of the refund (the whole stack) ✅: B takes over after the
   lease, replays decide, gets the same refund from Stripe (key); A wakes up and is stopped by its
   heartbeat or refused by the fence. 1 refund, 2 requests, refund saved by B, 1 email.
4. 30-second walk-through of a run, naming the functions ❌: couldn't do it. "Who does what" has
   been a weak spot since stage 1; Claude wrote a model answer into LEARNING.md.
5. Postgres queue vs Kafka ⚠️: explained SKIP LOCKED well, but the main reason is one transaction
   for the state and the work to do; with a separate queue that's two writes.
6. 10 s lease, 2-minute LLM step, no heartbeats ✅: every takeover redoes the step and is taken over
   again before it ends, so the run never finishes (not just wasted money).

## Results

- 9 chunks plus a flaky-test fix; full suite green; every new protection was broken on purpose
  once and the test caught it (migration lock, SKIP LOCKED, lease expiry, "still mine" release,
  claim check, heartbeat, run cancel, fence check, outbox claims).
- Chaos with 3 workers, 30 runs, 7–11 random kills: money moved exactly 30 times every run (Stripe
  called up to 32), no email lost, 0–1 duplicate emails; senders without claims → 57 duplicates.
- Demos by hand: two workers sharing runs (2/2 in about 12 s), a takeover after Ctrl+C that
  redid only the unsaved steps, and every email arriving twice before 3.8.

## Cases covered

- Several workers claiming at the same instant: every run goes to exactly one of them.
- A worker stopped halfway through a claim doesn't hold up the others.
- A crashed worker's run: freed when its lease expires, then taken over by exactly one worker.
- Several processes starting at the same time on a database that needs migrating.
- A worker crashing in the middle of a migration while others wait.
- Several worker programs sharing the runs: each run is executed by one worker.
- A slow worker's late release can't free a run that another worker now owns.
- A broken run doesn't starve the others: it's kept out for a moment after each failure.
- A release that fails (database down) heals itself when the lease expires.
- A run longer than its lease: heartbeats keep it with its worker; a crash still frees it
  within one lease.
- A worker that finds out it lost the run stops working on it, and goes on to other runs.
- Three workers killed and replaced at random while sharing 30 runs and the outbox: every run
  completes, money moves once per order, no email is lost, duplicates only from kills.
- Several senders running side by side: each email is delivered by one of them; a crashed
  sender's emails come back when its claim expires.
- A woken-up worker can't write to a run that was taken over, not even before its heartbeat
  notices: its saves are refused by the database (fencing tokens).

## Cases still open

- A worker that **freezes** while holding the migration lock: the others wait with no time limit.
- Calls to the **outside world** from a worker that lost its run still go out (fencing only
  guards our own writes); they're safe only where the receiver has idempotency keys.
- A call that **hangs forever** (no timeout): the heartbeats keep the run's lease alive and
  nobody ever takes it over.
- A **frozen** worker in the chaos test: kills can't create a live stale writer, so fencing is only
  covered by its unit test (a freeze needs SIGSTOP or an injected pause).
- A **failed sender pass** keeps its untried emails claimed until the claim expires: up to 30 s
  extra delay after an outage.
- A sender pass **slower than its claim**: the unmarked tail can be delivered twice.
- Everything listed as open at the end of stage 2, except the migration race.

## Weak areas: what I misunderstood → what made it click

- **The full walk-through of a run (end-of-stage review).** I know each piece, but can't yet tell
  the whole story with the right function at each step. Needs practice out loud.
- **Why Postgres and not a queue.** I explained how SKIP LOCKED works instead of why one database
  matters: one transaction for the state and the work to do.

- **Why `duplicates ≤ kills`.** I knew we're at-least-once but not why `== 0` is a bad check: it
  would fail at random, and making it pass means mark-first, which loses emails. (3.9 Q1)

- **SKIP LOCKED came back.** In the 3.8 prediction I said the other sender waits and re-checks;
  that's plain FOR UPDATE. SKIP LOCKED never waits.
- **A failed pass leaves its rows claimed.** I assumed the next pass retries them; they wait for
  the claim to expire. (3.8 Q2)

- **Why a counter beats a name.** With one worker per name, `claimed_by` looks enough; the case
  is a name that comes back (restarted pod) while the old copy is still alive. (3.7 Q1)
  Clicked with a minute-by-minute story (cable cut, new pod with the same name, old copy wakes
  up): "a copy brings back the same worker, so it's two workers at the same moment".
- **What fencing protects.** I first said it stops A's refund; it only refuses A's save. Outside
  calls are made safe by keys. (3.7 Q2)
- **Who does what (old, from stage 1).** Still leave out steps: who releases (`work`), who finds
  the run again (`ClaimRun`), who skips finished steps (replay in `Step`). (3.7 Q3)

- **An advisory lock stops only those who ask for it.** I expected the holder to block everything
  B does in the database. Clicked with the "in use" sign on a meeting-room door.
- **A lock doesn't refresh an answer you already have.** (3.1 Q1) If the check came before the
  wait, it's out of date after the wait.

- **Row lock for the whole run vs a column.** Both reserve the run, so they looked equal to me. The
  difference is what the reservation costs: an open transaction and a busy connection, versus a
  saved value. (3.2 Q1)
- **SKIP LOCKED.** I expected B to wait for A's locked row, twice (2 runs, then 1 run). It never
  waits: the next free run, or nothing.

- **Lease length.** I judged a 5 s lease as if heartbeats already existed. Without them, a
  short lease means taking over runs that are still being worked on. (3.3 Q1)

- **Plain FOR UPDATE after the wait.** I thought D would wait for A's row and then take it again
  on its old view. Postgres re-checks the row it waited for, because the check and the lock are
  one statement. That's the opposite of the migration check, which was a separate earlier step
  and went stale. (3.4 Q3)
- **When the takeover happens.** I first said 1 s after the crash; it's when the lease runs out.
  Clicked when I watched the slow demo with a 25 s lease.


## Strong areas

- 3.9: predictions 3 of 3, and saw on my own that a kill-only chaos test can't catch a missing
  fence check (it needs a freeze).
- 3.6: two old weak spots answered together (stale check vs FOR UPDATE's re-check), and saw that
  cancelling the worker's ctx would take a healthy worker down.
- 3.5: quiz 3 of 3 and predictions 3 of 3. Saw on my own that a heartbeat can't tell a hung call
  from progress, and named both costs of holding the row lock (a 3.2 weak spot, now fixed).
- 3.4: saw that a failed release is just like a crash (the lease handles it), and argued why
  random order is a weak fix for starvation (still luck, and loses oldest-first).
- 3.4: SKIP LOCKED, a weak spot since 3.2, answered right this time.
- 3.3: predicted the takeover test completely, and told the "transaction around Stripe" story to
  the end this time (a stage 2 weak spot).
- Explained by myself why the lock alone isn't enough and the column is needed (3.2).
- Pushed back on a quiz question with a real argument instead of guessing what Claude wanted.
- Worked out that the lock lives in the database, not in a connection.
- Predicted the five-worker test completely, with the right reasons.
- Saw that committed migration files survive the crash of the worker that ran them.

## Key design decisions

- Claim with a short row lock plus a `claimed_by` column, instead of a row lock held for the
  whole run.
- Find and mark in one statement; skip locked rows instead of queueing behind them.
- A worker claims only runs of agents it has code for.
- Release by ending the lease (the name stays), and only if the run is still ours.
- After a temporary error, keep the run out for one poll interval instead of retrying it at
  once, so a broken run can't starve the others.
- Heartbeats from their own goroutine every Lease/3, instead of extending the lease after each
  step; stop and wait for the heartbeat before releasing.
- Senders claim batches of outbox rows (SKIP LOCKED + an expiring claim of LEASE), instead of
  one dedicated sender; no heartbeats or fence for emails.
- A fencing counter checked inside the INSERT (with FOR SHARE), instead of a name check or a
  separate "still mine?" query; the token comes from the claim, never re-read later.
- A run ctx per run, cancelled by the heartbeat on a lost lease, instead of cancelling the
  worker's ctx; `Step` checks it itself instead of trusting each step's work to.
- Claims expire (leases) instead of waiting for their owner to give them back; the expiry uses
  the database clock, never the workers' clocks.
- One lock around the whole of `Migrate`, taken before the check, inside `Migrate` itself so no
  worker can forget it.
- A Postgres advisory lock rather than one chosen "migrator" worker: if that one were down,
  nobody would migrate.
