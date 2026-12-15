package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
	const claim = 100 * time.Millisecond
	SendPending(ctx, pool, kind, claim, func(_ context.Context, row store.OutboxRow) error {
		delivered[row.ID]++
		return errCrash
	})
	// Pass 2 (after the restart, once the crashed sender's claim expired):
	// the first email is still "unsent" → delivered again.
	time.Sleep(2 * claim)
	n, err := SendPending(ctx, pool, kind, claim, func(_ context.Context, row store.OutboxRow) error {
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
	time.Sleep(2 * claim)
	if n, _ := SendPending(ctx, pool, kind, claim, func(context.Context, store.OutboxRow) error {
		t.Fatal("delivered a row that was already sent")
		return nil
	}); n != 0 {
		t.Fatalf("pass 3: delivered %d, want 0", n)
	}
}

// Two senders (one per worker program) run passes at the same moment over 20
// queued emails. Each email must be delivered exactly ONCE.
func TestTwoSendersDeliverOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	kind := fmt.Sprintf("test-email-%d", time.Now().UnixNano())

	runID, _ := store.StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 1})
	tx, _ := pool.Begin(ctx)
	for i := range 20 {
		store.EnqueueOutbox(ctx, tx, runID, kind, map[string]int{"n": i})
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	delivered := map[int64]int{} // message id → how many times it arrived
	bySender := map[string]int{} // sender → how many it delivered
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range []string{"sender-a", "sender-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 5 { // a few passes each, like RunSender would make
				SendPending(ctx, pool, kind, time.Minute, func(_ context.Context, row store.OutboxRow) error {
					mu.Lock()
					delivered[row.ID]++
					bySender[name]++
					mu.Unlock()
					time.Sleep(5 * time.Millisecond) // the provider takes a moment
					return nil
				})
			}
		}()
	}
	close(start) // both senders start together
	wg.Wait()

	t.Logf("delivered by sender: %v", bySender)
	if len(delivered) != 20 {
		t.Errorf("%d different emails delivered, want 20", len(delivered))
	}
	for id, n := range delivered {
		if n != 1 {
			t.Errorf("email %d delivered %d times, want 1", id, n)
		}
	}
}
