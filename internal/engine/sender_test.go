package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
)

// Deliver first, mark after: a crash in between makes the email arrive TWICE
// (same message id), never zero times. Then everything is marked and a later
// pass delivers nothing.
func TestSenderDeliversAtLeastOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	kind := fmt.Sprintf("test-email-%d", time.Now().UnixNano()) // only this test's rows

	// Two queued emails, written the way Enqueue writes them (in a transaction).
	runID, _ := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 1})
	tx, _ := pool.Begin(ctx)
	first, _ := store.EnqueueOutbox(ctx, tx, runID, kind, map[string]string{"text": "first"})
	second, _ := store.EnqueueOutbox(ctx, tx, runID, kind, map[string]string{"text": "second"})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	delivered := map[int64]int{} // message id → how many times it arrived
	errCrash := errors.New("crash after delivering, before marking sent")

	// Pass 1: the first email goes out, then the "crash" before MarkSent.
	SendPending(ctx, pool, kind, func(_ context.Context, row store.OutboxRow) error {
		delivered[row.ID]++
		return errCrash
	})
	// Pass 2 (after the restart): the first email is still "unsent" → again.
	n, err := SendPending(ctx, pool, kind, func(_ context.Context, row store.OutboxRow) error {
		delivered[row.ID]++
		return nil
	})
	if err != nil || n != 2 {
		t.Fatalf("pass 2: delivered %d, err %v; want 2", n, err)
	}
	if delivered[first] != 2 || delivered[second] != 1 {
		t.Fatalf("deliveries = %v; want first ×2 (repeat after the crash), second ×1", delivered)
	}

	// Pass 3: everything is marked sent, nothing left to deliver.
	if n, _ := SendPending(ctx, pool, kind, func(context.Context, store.OutboxRow) error {
		t.Fatal("delivered a row that was already sent")
		return nil
	}); n != 0 {
		t.Fatalf("pass 3: delivered %d, want 0", n)
	}
}
