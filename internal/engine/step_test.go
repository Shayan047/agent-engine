package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = db.DefaultURL
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

// uniqueKey makes an idempotency key no earlier test run has used: the test
// database keeps its rows between runs, so a fixed key would find old runs.
func uniqueKey(t *testing.T) string {
	return fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
}

// Refund is a struct result, to show Step works for any type (generics).
type Refund struct {
	ID     string
	Amount int
}

// fakeTools counts how often each "outside world" call really happens.
type fakeTools struct {
	llmCalls, stripeCalls, emailCalls int
	emailFails                        bool // simulates a crash during the email step
	log                               func(format string, args ...any)
}

var errCrash = errors.New("worker crashed")

// refundAgent is the agent code. It always runs from the top.
func refundAgent(ctx context.Context, r *Run, tools *fakeTools) (string, Refund, error) {
	decision, err := Step(ctx, r, "decide", func(ctx context.Context, _ string) (string, error) {
		tools.llmCalls++
		answer := "approve"
		if tools.llmCalls > 1 {
			answer = "deny" // an LLM can answer differently the second time!
		}
		tools.log("    🔴 fake LLM called for real (call #%d) → %q", tools.llmCalls, answer)
		return answer, nil
	})
	if err != nil {
		return "", Refund{}, err
	}
	tools.log("  decide = %q", decision)
	refund, err := Step(ctx, r, "refund", func(ctx context.Context, _ string) (Refund, error) {
		tools.stripeCalls++
		tools.log("    🔴 fake Stripe called for real (call #%d) → refund $50", tools.stripeCalls)
		return Refund{ID: "re_abc", Amount: 50}, nil
	})
	if err != nil {
		return "", Refund{}, err
	}
	tools.log("  refund = %+v", refund)
	_, err = Step(ctx, r, "email", func(ctx context.Context, _ string) (bool, error) {
		tools.emailCalls++
		if tools.emailFails {
			tools.log("    🔴 fake email called for real (call #%d) → 💥 worker crashes", tools.emailCalls)
			return false, errCrash
		}
		tools.log("    🔴 fake email called for real (call #%d) → sent", tools.emailCalls)
		return true, nil
	})
	if err == nil {
		tools.log("  email = sent")
	}
	return decision, refund, err
}

func TestReplaySkipsFinishedSteps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	tools := &fakeTools{emailFails: true, log: t.Logf}

	runID, err := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	if err != nil {
		t.Fatal(err)
	}

	// Execution 1: decide + refund finish, then the worker "crashes" at email.
	t.Log("=== execution 1 (first worker) ===")
	r1, err := Resume(ctx, pool, runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := refundAgent(ctx, r1, tools); !errors.Is(err, errCrash) {
		t.Fatalf("execution 1: want crash, got %v", err)
	}

	// Execution 2: a fresh Run from the database, like a new worker.
	tools.emailFails = false
	t.Log("=== execution 2 (new worker, after the crash) ===")
	r2, err := Resume(ctx, pool, runID)
	if err != nil {
		t.Fatal(err)
	}
	decision, refund, err := refundAgent(ctx, r2, tools)
	if err != nil {
		t.Fatalf("execution 2: %v", err)
	}

	// The LLM and Stripe were each called ONCE in total, not once per execution.
	if tools.llmCalls != 1 || tools.stripeCalls != 1 {
		t.Fatalf("llm=%d stripe=%d, want 1 and 1", tools.llmCalls, tools.stripeCalls)
	}
	// Email failed once (not saved), then really ran: 2 attempts.
	if tools.emailCalls != 2 {
		t.Fatalf("email calls = %d, want 2", tools.emailCalls)
	}
	// Saved answers came back: "approve", not the "deny" a re-ask would give.
	if decision != "approve" || refund != (Refund{ID: "re_abc", Amount: 50}) {
		t.Fatalf("got %q %+v, want saved answers", decision, refund)
	}

	// Diary: RunStarted, decide, refund, the email's failed attempt (4.2), email.
	// Nothing duplicated.
	history, _ := store.LoadHistory(ctx, pool, runID)
	if len(history) != 5 || history[3].Type != "StepFailed" {
		t.Fatalf("history has %d events, want 5 (4th = StepFailed)", len(history))
	}
}

// The run was started with old code (decide → refund). While it was down, a
// fraud_check step was inserted before refund. Replay must stop at the
// mismatch, not hand "re_abc" to fraud_check and then refund a second time.
func TestReplayDetectsChangedCode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	stripeCalls, fraudCalls := 0, 0

	runID, err := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	if err != nil {
		t.Fatal(err)
	}

	// Old code: decide, refund. Both saved.
	r1, _ := Resume(ctx, pool, runID)
	Step(ctx, r1, "decide", func(context.Context, string) (string, error) { return "approve", nil })
	Step(ctx, r1, "refund", func(context.Context, string) (string, error) { stripeCalls++; return "re_abc", nil })

	// New code: decide, fraud_check, refund.
	r2, _ := Resume(ctx, pool, runID)
	if _, err := Step(ctx, r2, "decide", func(context.Context, string) (string, error) { return "approve", nil }); err != nil {
		t.Fatalf("decide should still replay fine: %v", err)
	}
	_, err = Step(ctx, r2, "fraud_check", func(context.Context, string) (string, error) { fraudCalls++; return "ok", nil })
	if !errors.Is(err, ErrNonDeterminism) {
		t.Fatalf("want ErrNonDeterminism, got %v", err)
	}
	t.Logf("stopped with: %v", err)

	if fraudCalls != 0 || stripeCalls != 1 {
		t.Fatalf("fraud=%d stripe=%d, want 0 and 1", fraudCalls, stripeCalls)
	}
	history, _ := store.LoadHistory(ctx, pool, runID)
	if len(history) != 3 {
		t.Fatalf("history has %d events, want 3 (nothing new written)", len(history))
	}
}

// The worker crashes INSIDE the refund step (Stripe was called, nothing was
// saved). The next execution redoes the step, and must hand the work the SAME
// key as the first try: that is what lets Stripe recognise the repeat.
// Another run's refund (same position) must get a different key.
func TestStepKeyIsStable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	errCrashMidStep := errors.New("crash after Stripe, before the save")

	var keys []string // the key each refund attempt was given
	refundAgent := func(r *Run, crash bool) error {
		if _, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) { return "approve", nil }); err != nil {
			return err
		}
		_, err := Step(ctx, r, "refund", func(_ context.Context, key string) (string, error) {
			keys = append(keys, key)
			if crash {
				return "", errCrashMidStep
			}
			return "re_abc", nil
		})
		return err
	}

	runID, _ := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	r1, _ := Resume(ctx, pool, runID)
	if err := refundAgent(r1, true); !errors.Is(err, errCrashMidStep) {
		t.Fatalf("execution 1: want the crash, got %v", err)
	}
	r2, _ := Resume(ctx, pool, runID) // a new execution, as after a restart
	if err := refundAgent(r2, false); err != nil {
		t.Fatalf("execution 2: %v", err)
	}

	want := fmt.Sprintf("run%d-step2", runID)
	if len(keys) != 2 || keys[0] != want || keys[1] != want {
		t.Fatalf("refund keys = %v, want [%s %s]", keys, want, want)
	}

	// A different run: same step position, different key.
	otherID, _ := store.StartRun(ctx, pool, uniqueKey(t)+"-other", "refund", map[string]int{"order_id": 456})
	r3, _ := Resume(ctx, pool, otherID)
	refundAgent(r3, false)
	if keys[2] == want {
		t.Fatalf("run %d reused run %d's key %q", otherID, runID, want)
	}
	t.Logf("keys: %v", keys)
}

// A hung call (it only stops when told to) is cut off at the step's time limit:
// Step returns ErrStepTimeout and saves nothing. The next execution redoes the
// step with the SAME key, so Stripe could recognise the repeat.
func TestStepTimeoutCutsOffHungWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	runID, err := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string

	// Execution 1: Stripe hangs. Without a timeout this Step would never return.
	r1, _ := Resume(ctx, pool, runID)
	start := time.Now()
	_, err = Step(ctx, r1, "refund", func(ctx context.Context, key string) (string, error) {
		keys = append(keys, key)
		<-ctx.Done() // hung: only the deadline ends it
		return "", ctx.Err()
	}, Timeout(100*time.Millisecond))
	took := time.Since(start)
	t.Logf("execution 1: %v (returned after %s)", err, took.Round(time.Millisecond))
	if !errors.Is(err, ErrStepTimeout) {
		t.Fatalf("execution 1: want ErrStepTimeout, got %v", err)
	}
	if took > 2*time.Second {
		t.Fatalf("Step took %s: the timeout didn't cut the work off", took)
	}
	// No result saved: only RunStarted + the failed attempt's note (4.2).
	if history, _ := store.LoadHistory(ctx, pool, runID); len(history) != 2 || history[1].Type != "StepFailed" {
		t.Fatalf("want RunStarted + StepFailed, got %d events", len(history))
	}

	// Execution 2: Stripe answers in time → the step is saved.
	r2, _ := Resume(ctx, pool, runID)
	got, err := Step(ctx, r2, "refund", func(ctx context.Context, key string) (string, error) {
		keys = append(keys, key)
		return "re_1", nil
	}, Timeout(100*time.Millisecond))
	if err != nil || got != "re_1" {
		t.Fatalf("execution 2: got %q, %v", got, err)
	}
	t.Logf("keys sent to Stripe: %v", keys)
	if keys[0] != keys[1] {
		t.Fatalf("retry used a different key: %v", keys)
	}
	if history, _ := store.LoadHistory(ctx, pool, runID); len(history) != 3 || history[2].Type != "StepCompleted" {
		t.Fatalf("want RunStarted + StepFailed + StepCompleted, got %d events", len(history))
	}
}

// Every failed attempt leaves a StepFailed note, so a NEW execution (another
// worker, after a crash) knows how many times this step has failed. A success
// starts the count again, and the notes never get in the way of replay.
func TestFailedAttemptsAreCounted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	runID, err := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	if err != nil {
		t.Fatal(err)
	}
	stripeDown := errors.New("stripe: 503 service unavailable")
	calls := 0
	refund := func(fail bool) func(context.Context, string) (string, error) {
		return func(context.Context, string) (string, error) {
			calls++
			if fail {
				return "", stripeDown
			}
			return "re_1", nil
		}
	}

	// Executions 1 and 2: Stripe is down. Each is a fresh Resume, like a new worker.
	for want := 0; want < 2; want++ {
		r, _ := Resume(ctx, pool, runID)
		if r.failures != want {
			t.Fatalf("before attempt %d: Resume counted %d failures, want %d", want+1, r.failures, want)
		}
		_, err := Step(ctx, r, "refund", refund(true))
		if !errors.Is(err, stripeDown) {
			t.Fatalf("attempt %d: want stripeDown, got %v", want+1, err)
		}
		// The attempt number travels up with the error (the worker's backoff reads it).
		var se *StepError
		if !errors.As(err, &se) || se.Attempt != want+1 {
			t.Fatalf("want a StepError for attempt %d, got %v", want+1, err)
		}
	}

	// Execution 3: knows it's attempt 3; Stripe is back.
	r3, _ := Resume(ctx, pool, runID)
	t.Logf("execution 3: Resume counted %d failed attempts", r3.failures)
	if r3.failures != 2 {
		t.Fatalf("want 2 failures, got %d", r3.failures)
	}
	if got, err := Step(ctx, r3, "refund", refund(false)); err != nil || got != "re_1" {
		t.Fatalf("attempt 3: got %q, %v", got, err)
	}

	// Execution 4: the step is replayed (no call), the count starts again at 0.
	r4, _ := Resume(ctx, pool, runID)
	if got, err := Step(ctx, r4, "refund", refund(true)); err != nil || got != "re_1" {
		t.Fatalf("replay: got %q, %v", got, err)
	}
	if r4.failures != 0 || calls != 3 {
		t.Fatalf("failures=%d calls=%d, want 0 and 3", r4.failures, calls)
	}

	// A lost lease (ctx pressed during the work) is not the step's fault: no note.
	runCtx, stopRun := context.WithCancel(ctx)
	_, _ = Step(runCtx, r4, "email", func(ctx context.Context, _ string) (bool, error) {
		stopRun() // the heartbeat presses the run's button mid-call
		return false, ctx.Err()
	})

	history, _ := store.LoadHistory(ctx, pool, runID)
	var types []string
	for _, ev := range history {
		types = append(types, ev.Type)
	}
	t.Logf("diary: %v", types)
	if want := "[RunStarted StepFailed StepFailed StepCompleted]"; fmt.Sprint(types) != want {
		t.Fatalf("diary = %v, want %s", types, want)
	}
}
