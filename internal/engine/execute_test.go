package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
)

func TestExecuteCompletesOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	runID, _ := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})

	calls := 0
	agent := func(ctx context.Context, r *Run) error {
		calls++
		_, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) { return "approve", nil })
		return err
	}

	if err := Execute(ctx, pool, runID, 0, agent); err != nil {
		t.Fatal(err)
	}
	if s, _ := store.RunStatus(ctx, pool, runID); s != "completed" {
		t.Fatalf("status = %q, want completed", s)
	}
	history, _ := store.LoadHistory(ctx, pool, runID)
	if last := history[len(history)-1]; last.Type != "RunCompleted" {
		t.Fatalf("last event = %s, want RunCompleted", last.Type)
	}

	// A finished run is refused; the agent code doesn't even start.
	if err := Execute(ctx, pool, runID, 0, agent); !errors.Is(err, ErrRunFinished) {
		t.Fatalf("second Execute: want ErrRunFinished, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("agent ran %d times, want 1", calls)
	}
}

func TestExecuteTemporaryVsPermanentFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	runID, _ := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	errMailDown := errors.New("mail server down")

	// Old code: decide + refund succeed, then email fails temporarily.
	oldCode := func(ctx context.Context, r *Run) error {
		Step(ctx, r, "decide", func(context.Context, string) (string, error) { return "approve", nil })
		Step(ctx, r, "refund", func(context.Context, string) (string, error) { return "re_abc", nil })
		_, err := Step(ctx, r, "email", func(context.Context, string) (bool, error) { return false, errMailDown })
		return err
	}
	if err := Execute(ctx, pool, runID, 0, oldCode); !errors.Is(err, errMailDown) {
		t.Fatalf("want mail error, got %v", err)
	}
	if s, _ := store.RunStatus(ctx, pool, runID); s != "running" {
		t.Fatalf("after temporary failure: status = %q, want running", s)
	}

	// New code with an inserted step: permanent failure.
	newCode := func(ctx context.Context, r *Run) error {
		Step(ctx, r, "decide", func(context.Context, string) (string, error) { return "approve", nil })
		_, err := Step(ctx, r, "fraud_check", func(context.Context, string) (string, error) { return "ok", nil })
		return err
	}
	if err := Execute(ctx, pool, runID, 0, newCode); !errors.Is(err, ErrNonDeterminism) {
		t.Fatalf("want ErrNonDeterminism, got %v", err)
	}
	if s, _ := store.RunStatus(ctx, pool, runID); s != "failed" {
		t.Fatalf("after non-determinism: status = %q, want failed", s)
	}
	history, _ := store.LoadHistory(ctx, pool, runID)
	if last := history[len(history)-1]; last.Type != "RunFailed" {
		t.Fatalf("last event = %s, want RunFailed", last.Type)
	}
}
