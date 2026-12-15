package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/fakestripe"
	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/Shayan047/agent-engine/internal/testutil"
)

// The stage-1 gap, closed: the worker dies AFTER Stripe refunded but BEFORE
// the refund step was saved. The next execution redoes the step with the
// same key, Stripe hands back the first refund, and money moves ONCE.
func TestCrashInsideRefundRefundsOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := db.Connect(ctx, db.DefaultURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	stripe, err := fakestripe.New(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}

	order := testutil.UniqueID(t, ctx, pool) // an order no other test uses
	runID, err := store.StartRun(ctx, pool, fmt.Sprintf("refund-order-%d", order),
		"refund", map[string]int64{"order_id": order})
	if err != nil {
		t.Fatal(err)
	}

	// Execution 1: Stripe refunds, then the "crash" before the save.
	err = engine.Execute(ctx, pool, runID, 0, Refund(RefundOptions{Stripe: stripe, CrashInside: "refund"}))
	if !errors.Is(err, ErrSimulatedCrash) {
		t.Fatalf("execution 1: want the crash, got %v", err)
	}
	if n, _ := stripe.RefundCount(ctx, order); n != 1 {
		t.Fatalf("after the crash: money moved %d times, want 1", n)
	}

	// Execution 2 (as after a restart): the refund step runs AGAIN, same key.
	if err := engine.Execute(ctx, pool, runID, 0, Refund(RefundOptions{Stripe: stripe})); err != nil {
		t.Fatalf("execution 2: %v", err)
	}
	if n, _ := stripe.RefundCount(ctx, order); n != 1 {
		t.Fatalf("after the redo: money moved %d times, want still 1", n)
	}

	// The diary saved Stripe's FIRST refund id (from execution 1).
	var stripeID int64
	pool.QueryRow(ctx, `SELECT id FROM fake_stripe_refunds WHERE order_id = $1`, order).Scan(&stripeID)
	history, _ := store.LoadHistory(ctx, pool, runID)
	var saved string
	for _, ev := range history {
		var p struct {
			Name   string          `json:"name"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Name == "refund" {
			json.Unmarshal(p.Result, &saved)
		}
	}
	if want := fmt.Sprintf("re_%d", stripeID); saved != want {
		t.Fatalf("saved refund = %q, want Stripe's first refund %q", saved, want)
	}
	if status, _ := store.RunStatus(ctx, pool, runID); status != "completed" {
		t.Fatalf("status = %q, want completed", status)
	}
}
