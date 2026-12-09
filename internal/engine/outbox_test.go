package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
)

// However the run is repeated, exactly ONE "send this email" row may exist:
// a replay must skip, and a stale worker's row must be rolled back together
// with its refused event.
func TestEnqueueWritesExactlyOneOutboxRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	runID, _ := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
	outboxRows := func() int {
		var n int
		pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE run_id = $1`, runID).Scan(&n)
		return n
	}
	email := map[string]any{"order_id": 123, "text": "Your $50 refund is on its way"}

	// Two workers load the same diary (nothing enqueued yet). Worker A is fast.
	workerA, _ := Resume(ctx, pool, runID)
	workerB, _ := Resume(ctx, pool, runID) // will be stale by the time it acts

	id, err := Enqueue(ctx, workerA, "email", "email", email)
	if err != nil {
		t.Fatal(err)
	}
	if outboxRows() != 1 {
		t.Fatalf("after A: %d outbox rows, want 1", outboxRows())
	}

	// Stale worker B: its event #2 is refused, and its outbox row goes with it.
	if _, err := Enqueue(ctx, workerB, "email", "email", email); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale worker: err = %v, want ErrConflict", err)
	}
	if outboxRows() != 1 {
		t.Fatalf("after stale B: %d outbox rows, want still 1", outboxRows())
	}

	// Replay (a new execution after a crash): skips, returns the same row id.
	replayed, _ := Resume(ctx, pool, runID)
	again, err := Enqueue(ctx, replayed, "email", "email", email)
	if err != nil || again != id {
		t.Fatalf("replay: id %d, err %v; want the saved id %d", again, err, id)
	}
	if outboxRows() != 1 {
		t.Fatalf("after replay: %d outbox rows, want still 1", outboxRows())
	}
}
