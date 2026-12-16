// Package agents holds example agent code (the "recipes") with fake tools.
package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/fakestripe"
)

// ErrSimulatedCrash is returned by a step that "crashes" halfway: the outside
// world was already called, but the step fails before Step can save it. For
// the diary that's the same as a real crash: nothing saved.
var ErrSimulatedCrash = errors.New("agents: simulated crash inside a step")

// RefundOptions tweak the fake refund agent for demos.
type RefundOptions struct {
	Stripe      *fakestripe.Stripe // where refunds really happen (remembers keys)
	StepDelay   time.Duration      // pause inside each step, so you have time to kill the process
	CrashAfter  string             // demo only: exit the process right after this step is saved
	CrashInside string             // demo only: "refund" = fail after Stripe refunded, before the save
	FraudCheck  bool               // demo only: "new code" with an extra step (non-determinism)
}

// Refund returns the refund agent: decide → (fraud_check) → refund → email.
// A 🔴 line means the outside world was really called; no 🔴 = from the diary.
func Refund(o RefundOptions) engine.AgentFunc {
	return func(ctx context.Context, r *engine.Run) error {
		var in struct {
			OrderID int64 `json:"order_id"`
		}
		if err := json.Unmarshal(r.Input, &in); err != nil {
			return fmt.Errorf("refund agent: bad input %s: %w", r.Input, err)
		}

		decision, err := engine.Step(ctx, r, "decide", func(ctx context.Context, _ string) (string, error) {
			o.wait("asking the LLM")
			fmt.Println("   🔴 LLM (fake) → \"approve\"")
			return "approve", nil
		}, engine.Timeout(3*time.Minute)) // LLM calls are slow but healthy: a bigger limit than Stripe's default

		if err != nil {
			return err
		}
		fmt.Printf("✔ run %d: decide = %q\n", r.ID, decision)
		o.crashIf("decide")
		if decision != "approve" {
			return nil
		}

		if o.FraudCheck {
			if _, err := engine.Step(ctx, r, "fraud_check", func(ctx context.Context, _ string) (string, error) {
				fmt.Println("   🔴 fraud check (fake) → ok")
				return "ok", nil
			}); err != nil {
				return err
			}
		}

		refundID, err := engine.Step(ctx, r, "refund", func(ctx context.Context, key string) (string, error) {
			o.wait("calling Stripe")
			// Step's key goes to Stripe. A redo of this step (after a crash)
			// sends the SAME key, so Stripe returns the first refund instead
			// of moving money again.
			id, err := o.Stripe.Refund(ctx, key, in.OrderID, 5000) // $50.00
			if err != nil {
				return "", err
			}
			n, _ := o.Stripe.RefundCount(ctx, in.OrderID)
			fmt.Printf("   🔴 Stripe (fake) → %s for order %d, key %s · money moved for this order: %d time(s)\n",
				id, in.OrderID, key, n)
			if o.CrashInside == "refund" {
				fmt.Println("💥 simulated crash INSIDE refund: Stripe refunded, nothing saved yet")
				return "", ErrSimulatedCrash
			}
			o.replyTime() // the money moved; the reply is still on its way back
			return id, nil
		})
		if err != nil {
			return err
		}
		fmt.Printf("✔ run %d: refund = %q\n", r.ID, refundID)
		o.crashIf("refund")

		// Email has no idempotency key, so the step doesn't send it: it writes
		// "please send this" into the outbox, in one transaction with the
		// step's event. Exactly one row, however often the run is repeated.
		outboxID, err := engine.Enqueue(ctx, r, "email", "email", map[string]any{
			"order_id": in.OrderID,
			"text":     fmt.Sprintf("Your refund %s of $50 is on its way", refundID),
		})
		if err != nil {
			return err
		}
		fmt.Printf("✔ run %d: email queued in the outbox (row %d)\n", r.ID, outboxID)
		o.crashIf("email")
		return nil
	}
}

func (o RefundOptions) wait(what string) {
	if o.StepDelay > 0 {
		fmt.Printf("   ⏳ %s... (%s)\n", what, o.StepDelay)
		time.Sleep(o.StepDelay)
	}
}

// replyTime models a real network call's way BACK: the outside world already
// acted, but we don't know yet. A crash here is the dangerous one (done, not
// saved), so the chaos test needs this window to be wider than a few ms.
func (o RefundOptions) replyTime() {
	time.Sleep(o.StepDelay / 2)
}

// crashIf kills the process on the spot, like a real crash: no cleanup runs.
func (o RefundOptions) crashIf(step string) {
	if o.CrashAfter == step {
		fmt.Printf("💥 simulated crash right after %q: process exits now\n", step)
		os.Exit(1)
	}
}
