// Command demo drives refund runs by hand, one process per command, so you
// can watch the runs/events tables (e.g. in DBeaver) between commands:
//
//	go run ./cmd/demo start                       → a new order, creates a run, prints its id
//	go run ./cmd/demo start 777                   → order 777; again with 777 → same run id
//	go run ./cmd/demo run 1 --crash-after refund  → runs the agent, dies after "refund" is saved
//	go run ./cmd/demo run 1 --crash-inside refund → dies after Stripe refunded, BEFORE the save
//	go run ./cmd/demo run 1                       → a NEW process resumes run 1
//	go run ./cmd/demo run 1 --with-fraud-check    → "new code" with an extra step
//
// With the worker (go run ./cmd/engine) running, only `start` is needed:
// the worker finds the run by itself.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"github.com/Shayan047/agent-engine/internal/agents"
	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/fakestripe"
	"github.com/Shayan047/agent-engine/internal/store"
)

const usage = "usage: demo start [order_id] | demo run <run_id> [--crash-after <step> | --crash-inside refund | --with-fraud-check]"

func main() {
	if len(os.Args) < 2 {
		log.Fatal(usage)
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
		// The shop refunds one order. Its idempotency key is derived from the
		// order, so retrying the same order sends the same key AND the same
		// input (a different input under one key would be ErrKeyReused).
		orderID := time.Now().UnixNano() % 1_000_000 // a fresh order by default
		if len(os.Args) >= 3 {
			if orderID, err = strconv.ParseInt(os.Args[2], 10, 64); err != nil {
				log.Fatal(err)
			}
		}
		key := fmt.Sprintf("refund-order-%d", orderID)
		runID, err := store.StartRun(ctx, pool, key, "refund", map[string]int64{"order_id": orderID})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("✅ key %q → run %d\n", key, runID)
		fmt.Printf("📨 reply to the shop: {\"run_id\": %d}\n", runID)

	case "run":
		if len(os.Args) < 3 {
			log.Fatal(usage)
		}
		runID, err := strconv.ParseInt(os.Args[2], 10, 64)
		if err != nil {
			log.Fatal(err)
		}
		stripe, err := fakestripe.New(ctx, pool)
		if err != nil {
			log.Fatal(err)
		}
		opts := agents.RefundOptions{Stripe: stripe}
		if len(os.Args) == 5 && os.Args[3] == "--crash-after" {
			opts.CrashAfter = os.Args[4]
		}
		if len(os.Args) == 5 && os.Args[3] == "--crash-inside" {
			opts.CrashInside = os.Args[4]
		}
		if len(os.Args) == 4 && os.Args[3] == "--with-fraud-check" {
			opts.FraudCheck = true // pretend a developer deployed changed agent code
		}
		// A hand-driven run isn't claimed: take its CURRENT token. (Meant for
		// when no worker is running; a worker's claim would fence this out.)
		var fence int64
		if err := pool.QueryRow(ctx, `SELECT fence FROM runs WHERE id = $1`, runID).Scan(&fence); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("👷 executing run %d (process id %d)\n", runID, os.Getpid())
		err = engine.Execute(ctx, pool, runID, fence, agents.Refund(opts))
		if errors.Is(err, agents.ErrSimulatedCrash) {
			os.Exit(1) // the process dies; the refund step was never saved
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("🏁 run completed (event RunCompleted, status = completed)")

	default:
		log.Fatalf("unknown command %q", os.Args[1])
	}
}
