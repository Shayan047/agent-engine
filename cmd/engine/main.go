// Command engine is the worker: it keeps finding unfinished runs in Postgres
// and executes them. Start runs with `go run ./cmd/demo start`.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/Shayan047/agent-engine/internal/agents"
	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/fakestripe"
)

func main() {
	ctx := context.Background()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = db.DefaultURL
	}
	pool, err := db.Connect(ctx, url)
	if err != nil {
		log.Fatal(err) // no database = nothing to do; stop now
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatal(err)
	}

	stripe, err := fakestripe.New(ctx, pool)
	if err != nil {
		log.Fatal(err)
	}

	// The recipes this worker knows. Steps take 2s so you can kill it mid-run.
	registry := engine.Registry{
		"refund": agents.Refund(agents.RefundOptions{Stripe: stripe, StepDelay: 2 * time.Second}),
	}

	// No Ctrl+C handling on purpose: Ctrl+C kills the process instantly,
	// exactly like a crash. Restart it and watch it resume.
	log.Printf("worker started (pid %d): polling every 1s. Ctrl+C = crash", os.Getpid())
	engine.RunWorker(ctx, pool, registry, time.Second, log.Printf)
}
