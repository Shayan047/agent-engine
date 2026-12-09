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

	// Settings the chaos test changes (the defaults suit a human watching):
	// short steps so kills land everywhere, fast polling, and an agent name
	// of its own so this worker ignores every other run in the database.
	stepDelay := envDuration("STEP_DELAY", 2*time.Second)
	pollEvery := envDuration("POLL_EVERY", time.Second)
	agentName := os.Getenv("AGENT_NAME")
	if agentName == "" {
		agentName = "refund"
	}

	// The recipes this worker knows. Steps take 2s so you can kill it mid-run.
	registry := engine.Registry{
		agentName: agents.Refund(agents.RefundOptions{Stripe: stripe, StepDelay: stepDelay}),
	}

	// No Ctrl+C handling on purpose: Ctrl+C kills the process instantly,
	// exactly like a crash. Restart it and watch it resume.
	log.Printf("worker started (pid %d): polling every %s. Ctrl+C = crash", os.Getpid(), pollEvery)
	engine.RunWorker(ctx, pool, registry, pollEvery, log.Printf)
}

// envDuration reads a duration like "30ms" from the environment, or returns def.
func envDuration(name string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil {
		return def
	}
	return d
}
