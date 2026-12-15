// Command engine is the worker: it keeps finding unfinished runs in Postgres
// and executes them. Start runs with `go run ./cmd/demo start`.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/Shayan047/agent-engine/internal/agents"
	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/engine"
	"github.com/Shayan047/agent-engine/internal/fakemail"
	"github.com/Shayan047/agent-engine/internal/fakestripe"
	"github.com/Shayan047/agent-engine/internal/store"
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

	// LEASE: how long a claimed run stays ours without a heartbeat. Heartbeats
	// extend it every LEASE/3, so a run may take longer than LEASE; after a
	// crash, another worker takes over within LEASE.
	// Settings the chaos test changes (the defaults suit a human watching):
	// short steps so kills land everywhere, fast polling, and an agent name
	// of its own so this worker ignores every other run in the database.
	stepDelay := envDuration("STEP_DELAY", 2*time.Second)
	pollEvery := envDuration("POLL_EVERY", time.Second)
	lease := envDuration("LEASE", 30*time.Second)
	agentName := os.Getenv("AGENT_NAME")
	if agentName == "" {
		agentName = "refund"
	}

	// The recipes this worker knows. Steps take 2s so you can kill it mid-run.
	registry := engine.Registry{
		agentName: agents.Refund(agents.RefundOptions{Stripe: stripe, StepDelay: stepDelay}),
	}

	// The outbox sender runs next to the run loop, in its own goroutine: it
	// delivers queued emails to the (fake) provider, then marks them sent.
	mailbox, err := fakemail.New(ctx, pool)
	if err != nil {
		log.Fatal(err)
	}
	deliver := func(ctx context.Context, row store.OutboxRow) error {
		// The request is on its way to the provider: nothing delivered yet.
		time.Sleep(stepDelay / 2)
		if err := mailbox.Send(ctx, row.ID, row.Payload); err != nil {
			return err
		}
		fmt.Printf("   🔴 email (fake) → delivered, message id %d\n", row.ID)
		// The provider's "ok" is still on its way back: a crash here means
		// delivered but not marked sent (the chaos test needs this window).
		time.Sleep(stepDelay / 2)
		return nil
	}
	// The sender claims emails for LEASE too: far longer than a pass takes, so
	// a fixed claim is enough (no heartbeats), and after a crash they come back.
	go engine.RunSender(ctx, pool, "email", deliver, lease, pollEvery, log.Printf)

	// No Ctrl+C handling on purpose: Ctrl+C kills the process instantly,
	// exactly like a crash. Restart it and watch it resume.
	// Unique per process: two workers on one laptop get different pids.
	host, _ := os.Hostname()
	name := fmt.Sprintf("%s-%d", host, os.Getpid())
	log.Printf("worker %s started: lease %s, polling every %s. Ctrl+C = crash", name, lease, pollEvery)
	engine.RunWorker(ctx, pool, registry,
		engine.WorkerConfig{Name: name, Lease: lease, PollEvery: pollEvery}, log.Printf)
}

// envDuration reads a duration like "30ms" from the environment, or returns def.
func envDuration(name string, def time.Duration) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil {
		return def
	}
	return d
}
