package engine

import (
	"context"
	"errors"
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
	decision, err := Step(ctx, r, "decide", func(ctx context.Context) (string, error) {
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
	refund, err := Step(ctx, r, "refund", func(ctx context.Context) (Refund, error) {
		tools.stripeCalls++
		tools.log("    🔴 fake Stripe called for real (call #%d) → refund $50", tools.stripeCalls)
		return Refund{ID: "re_abc", Amount: 50}, nil
	})
	if err != nil {
		return "", Refund{}, err
	}
	tools.log("  refund = %+v", refund)
	_, err = Step(ctx, r, "email", func(ctx context.Context) (bool, error) {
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

	runID, err := store.StartRun(ctx, pool, "refund", map[string]int{"order_id": 123})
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

	// Diary: RunStarted, decide, refund, email. Nothing duplicated.
	history, _ := store.LoadHistory(ctx, pool, runID)
	if len(history) != 4 {
		t.Fatalf("history has %d events, want 4", len(history))
	}
}
