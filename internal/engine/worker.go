package engine

import (
	"context"
	"errors"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Registry maps an agent's name (runs.agent, e.g. "refund") to its code.
// The recipes are compiled into the worker; the database only says which one.
type Registry map[string]AgentFunc

// WorkerConfig says who a worker is and how it paces itself.
type WorkerConfig struct {
	Name      string        // unique per process, e.g. "laptop-8532"; written into claimed_by
	Lease     time.Duration // how long a claim lasts; no heartbeats yet, so longer than a whole run
	PollEvery time.Duration // pause when there is nothing to claim, and before retrying a failed run
}

// RunWorker claims one run at a time, executes it and releases it, until ctx
// is cancelled. Several workers can run side by side: a claimed run belongs
// to one of them, and a crashed worker's run comes back when its lease expires.
func RunWorker(ctx context.Context, pool *pgxpool.Pool, agents Registry,
	cfg WorkerConfig, logf func(format string, args ...any)) {
	// Claim only runs this worker has code for (see store.ClaimRun).
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}

	for ctx.Err() == nil {
		run, ok, err := store.ClaimRun(ctx, pool, cfg.Name, names, cfg.Lease)
		if err != nil && ctx.Err() == nil {
			logf("worker %s: claim: %v (will retry)", cfg.Name, err) // e.g. Postgres restarting
		}
		if ok {
			if work(ctx, pool, agents, cfg, run, logf) {
				continue // done: look for the next run straight away
			}
		}
		// Nothing to claim, or the run failed: pause before asking again.
		select {
		case <-ctx.Done():
		case <-time.After(cfg.PollEvery):
		}
	}
}

// work executes one claimed run, then releases it. It reports whether the run
// is finished (true) or failed temporarily and should be retried later (false).
func work(ctx context.Context, pool *pgxpool.Pool, agents Registry, cfg WorkerConfig,
	run store.RunRef, logf func(format string, args ...any)) bool {
	logf("worker %s: claimed run %d (%s)", cfg.Name, run.ID, run.Agent)
	err := Execute(ctx, pool, run.ID, agents[run.Agent])

	retryAfter := time.Duration(0)
	switch {
	case err == nil:
		logf("worker %s: run %d completed", cfg.Name, run.ID)
	case errors.Is(err, ErrRunFinished):
		// already finished by someone else: nothing to do
	case errors.Is(err, ErrNonDeterminism):
		logf("worker %s: run %d failed: %v", cfg.Name, run.ID, err)
	default:
		// Temporary: the run stays "running". Free it after a pause, so this
		// worker moves on to other runs instead of hammering a broken one.
		logf("worker %s: run %d: %v (will retry)", cfg.Name, run.ID, err)
		retryAfter = cfg.PollEvery
	}
	// WithoutCancel: still release on shutdown. If this fails, the lease
	// simply expires on its own: slower, never wrong.
	if err := store.ReleaseRun(context.WithoutCancel(ctx), pool, run.ID, cfg.Name, retryAfter); err != nil {
		logf("worker %s: %v", cfg.Name, err)
	}
	return retryAfter == 0
}
