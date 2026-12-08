// Package agents holds example agent code (the "recipes") with fake tools.
package agents

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Shayan047/agent-engine/internal/engine"
)

// RefundOptions tweak the fake refund agent for demos.
type RefundOptions struct {
	StepDelay  time.Duration // pause inside each step, so you have time to kill the process
	CrashAfter string        // demo only: exit the process right after this step is saved
	FraudCheck bool          // demo only: "new code" with an extra step (non-determinism)
}

// Refund returns the refund agent: decide → (fraud_check) → refund → email.
// A 🔴 line means the outside world was really called; no 🔴 = from the diary.
func Refund(o RefundOptions) engine.AgentFunc {
	return func(ctx context.Context, r *engine.Run) error {
		decision, err := engine.Step(ctx, r, "decide", func(ctx context.Context, _ string) (string, error) {
			o.wait("asking the LLM")
			fmt.Println("   🔴 LLM (fake) → \"approve\"")
			return "approve", nil
		})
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
			fmt.Printf("   🔴 Stripe (fake) → refunded $50, id re_abc (idempotency key %s)\n", key)
			return "re_abc", nil
		})
		if err != nil {
			return err
		}
		fmt.Printf("✔ run %d: refund = %q\n", r.ID, refundID)
		o.crashIf("refund")

		if _, err := engine.Step(ctx, r, "email", func(ctx context.Context, _ string) (bool, error) {
			o.wait("sending the email")
			fmt.Println("   🔴 email (fake) → sent")
			return true, nil
		}); err != nil {
			return err
		}
		fmt.Printf("✔ run %d: email = sent\n", r.ID)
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

// crashIf kills the process on the spot, like a real crash: no cleanup runs.
func (o RefundOptions) crashIf(step string) {
	if o.CrashAfter == step {
		fmt.Printf("💥 simulated crash right after %q: process exits now\n", step)
		os.Exit(1)
	}
}
