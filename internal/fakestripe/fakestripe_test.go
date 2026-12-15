package fakestripe

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/testutil"
)

// Our engine re-sends the refund with the same key (a step redone after a
// crash): money must move ONCE. Then the other rows of the key table.
func TestRefundRemembersKeys(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := db.Connect(ctx, db.DefaultURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	stripe, err := New(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	order := testutil.UniqueID(t, ctx, pool) // an order no other test uses
	key := fmt.Sprintf("run%d-step2", order)

	first, err := stripe.Refund(ctx, key, order, 5000)
	if err != nil {
		t.Fatal(err)
	}
	// Same key, same parameters: the repeat gets the FIRST refund back.
	again, err := stripe.Refund(ctx, key, order, 5000)
	if err != nil || again != first {
		t.Fatalf("repeat: %q, %v; want %q", again, err, first)
	}
	if n, _ := stripe.RefundCount(ctx, order); n != 1 {
		t.Fatalf("money moved %d times, want 1", n)
	}

	// Same key, different amount: refused.
	if _, err := stripe.Refund(ctx, key, order, 9900); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("different amount: err = %v, want ErrKeyReused", err)
	}

	// Different key, same order: a genuine second refund.
	second, err := stripe.Refund(ctx, key+"-other", order, 5000)
	if err != nil || second == first {
		t.Fatalf("new key: %q, %v; want a new refund", second, err)
	}
	if n, _ := stripe.RefundCount(ctx, order); n != 2 {
		t.Fatalf("money moved %d times, want 2", n)
	}
	t.Logf("refunds: first=%s repeat=%s second=%s", first, again, second)
}
