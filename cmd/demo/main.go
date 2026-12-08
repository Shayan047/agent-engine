// Command demo drives refund runs by hand, one process per command, so you
// can watch the runs/events tables (e.g. in DBeaver) between commands:
//
//	go run ./cmd/demo start                      → creates a run, prints its id
//	go run ./cmd/demo start refund-order-123     → same key twice → same run id
//	go run ./cmd/demo run 1 --crash-after refund → runs the agent, dies after "refund"
//	go run ./cmd/demo run 1                      → a NEW process resumes run 1
//	go run ./cmd/demo run 1 --with-fraud-check   → "new code" with an extra step
//
// With the worker (go run ./cmd/engine) running, only `start` is needed:
// the worker finds the run by itself.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/Shayan047/agent-engine/internal/agents"
	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: demo start [idempotency_key] | demo run <run_id> [--crash-after <step> | --with-fraud-check]")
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
		// The shop's idempotency key. Without one we make a fresh key, so
		// every plain `start` is a new request (a new run).
		key := fmt.Sprintf("demo-%d", time.Now().UnixNano())
		if len(os.Args) >= 3 {
			key = os.Args[2] // a retry: send the SAME key again
		}
		runID, err := store.StartRun(ctx, pool, key, "refund", map[string]int{"order_id": 123})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("✅ key %q → run %d\n", key, runID)
		fmt.Printf("📨 reply to the shop: {\"run_id\": %d}\n", runID)

	case "run":
		if len(os.Args) < 3 {
			log.Fatal("usage: demo run <run_id> [--crash-after <step> | --with-fraud-check]")
		}
		runID, err := strconv.ParseInt(os.Args[2], 10, 64)
		if err != nil {
			log.Fatal(err)
		}
		var opts agents.RefundOptions
		if len(os.Args) == 5 && os.Args[3] == "--crash-after" {
			opts.CrashAfter = os.Args[4]
		}
		if len(os.Args) == 4 && os.Args[3] == "--with-fraud-check" {
			opts.FraudCheck = true // pretend a developer deployed changed agent code
		}
		fmt.Printf("👷 executing run %d (process id %d)\n", runID, os.Getpid())
		if err := engine.Execute(ctx, pool, runID, agents.Refund(opts)); err != nil {
			log.Fatal(err)
		}
		fmt.Println("🏁 run completed (event RunCompleted, status = completed)")

	default:
		log.Fatalf("unknown command %q", os.Args[1])
	}
}
