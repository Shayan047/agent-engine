// Command demo lets you drive one refund run by hand, one process at a time,
// and watch the runs/events tables (e.g. in DBeaver) between commands:
//
//	go run ./cmd/demo start                      → creates a run, prints its id
//	go run ./cmd/demo run 1 --crash-after refund → runs the agent, dies after "refund"
//	go run ./cmd/demo run 1                      → a NEW process resumes run 1
//	go run ./cmd/demo run 1 --with-fraud-check   → "new code" with an extra step
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"

	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: demo start | demo run <run_id> [--crash-after decide|refund|email]")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, db.DefaultURL)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatal(err)
	}

	switch os.Args[1] {
	case "start":
		runID, err := store.StartRun(ctx, pool, "refund", map[string]int{"order_id": 123})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("✅ run %d started (runs row + event #1 RunStarted)\n", runID)
		fmt.Printf("📨 reply to the shop: {\"run_id\": %d}\n", runID)

	case "run":
		if len(os.Args) < 3 {
			log.Fatal("usage: demo run <run_id> [--crash-after <step>]")
		}
		runID, err := strconv.ParseInt(os.Args[2], 10, 64)
		if err != nil {
			log.Fatal(err)
		}
		crashAfter, fraudCheck := "", false
		if len(os.Args) == 5 && os.Args[3] == "--crash-after" {
			crashAfter = os.Args[4]
		}
		if len(os.Args) == 4 && os.Args[3] == "--with-fraud-check" {
			fraudCheck = true // pretend a developer deployed changed agent code
		}
		fmt.Printf("👷 worker picked up run %d (process id %d)\n", runID, os.Getpid())
		// Execute resumes the run, runs the agent, then marks it completed/failed.
		err = engine.Execute(ctx, pool, runID, func(ctx context.Context, r *engine.Run) error {
			return refundAgent(ctx, r, crashAfter, fraudCheck)
		})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("🏁 run completed (event RunCompleted, status = completed)")

	default:
		log.Fatalf("unknown command %q", os.Args[1])
	}
}

// refundAgent is the agent code. Every execution runs it from the top.
// A 🔴 line means the outside world was really called; no 🔴 = from the diary.
func refundAgent(ctx context.Context, r *engine.Run, crashAfter string, fraudCheck bool) error {
	decision, err := engine.Step(ctx, r, "decide", func(ctx context.Context) (string, error) {
		fmt.Println("   🔴 calling LLM (fake) → \"approve\"")
		return "approve", nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("✔ decide = %q\n", decision)
	crashIf(crashAfter, "decide")

	if fraudCheck { // the "new code": a step inserted before refund
		if _, err := engine.Step(ctx, r, "fraud_check", func(ctx context.Context) (string, error) {
			fmt.Println("   🔴 running fraud check (fake) → ok")
			return "ok", nil
		}); err != nil {
			return err
		}
		fmt.Println("✔ fraud_check = ok")
	}

	refundID, err := engine.Step(ctx, r, "refund", func(ctx context.Context) (string, error) {
		fmt.Println("   🔴 calling Stripe (fake) → refund $50, id re_abc")
		return "re_abc", nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("✔ refund = %q\n", refundID)
	crashIf(crashAfter, "refund")

	_, err = engine.Step(ctx, r, "email", func(ctx context.Context) (bool, error) {
		fmt.Println("   🔴 sending email (fake)")
		return true, nil
	})
	if err != nil {
		return err
	}
	fmt.Println("✔ email = sent")
	crashIf(crashAfter, "email")
	return nil
}

// crashIf kills the process on the spot, like a real crash: no cleanup runs.
func crashIf(crashAfter, step string) {
	if crashAfter == step {
		fmt.Printf("💥 simulated crash right after %q: process exits now\n", step)
		os.Exit(1)
	}
}
