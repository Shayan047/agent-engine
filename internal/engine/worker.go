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
	Lease     time.Duration // how long a claim lasts without a heartbeat; extended every Lease/3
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

	// The run gets its own stop button (child of ctx): pressing it stops this
	// run only, and the worker goes on to the next one.
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()

	// Heartbeat in the background while the agent runs (lane 2 of this run).
	// It holds the run's stop button and presses it if the lease is lost.
	hbCtx, stopHeartbeat := context.WithCancel(ctx)
	hbDone := make(chan struct{})
	go func() {
		heartbeat(hbCtx, pool, cfg, run.ID, stopRun, logf)
		close(hbDone)
	}()

	err := Execute(runCtx, pool, run.ID, run.Fence, agents[run.Agent])

	// Stop the heartbeat and WAIT until it has returned, before releasing:
	// a tick landing after the release would push the lease forward again
	// and keep the run blocked for a whole lease.
	stopHeartbeat()
	<-hbDone

	retryAfter := time.Duration(0)
	finished := true
	switch {
	case err == nil:
		logf("worker %s: run %d completed", cfg.Name, run.ID)
	case errors.Is(err, ErrRunFinished):
		// already finished by someone else: nothing to do
	case errors.Is(err, ErrNonDeterminism):
		logf("worker %s: run %d failed: %v", cfg.Name, run.ID, err)
	case errors.Is(err, store.ErrFenced), runCtx.Err() != nil && ctx.Err() == nil:
		// Another worker owns the run now: either our heartbeat noticed (our
		// button was pressed, not Ctrl+C), or a save was refused before it did
		// (our token is stale). Stop and move on; the release changes nothing.
		logf("worker %s: stopped run %d, it belongs to another worker now", cfg.Name, run.ID)
	default:
		// Temporary: the run stays "running". Free it after a pause that grows
		// with every failed attempt (backoff + jitter). The pause is stored in
		// the lease, in Postgres: this worker moves straight on to other runs,
		// and a crash doesn't forget the wait.
		attempt := 1 // a failure outside a step (e.g. loading the diary) counts as a first try
		var se *StepError
		if errors.As(err, &se) {
			attempt = se.Attempt
		}
		retryAfter = backoff(cfg.PollEvery, attempt)
		finished = false
		logf("worker %s: run %d: %v (will retry in %s)", cfg.Name, run.ID, err, retryAfter.Round(time.Millisecond))
	}
	// WithoutCancel: still release on shutdown. If this fails, the lease
	// simply expires on its own: slower, never wrong.
	if err := store.ReleaseRun(context.WithoutCancel(ctx), pool, run.ID, cfg.Name, retryAfter); err != nil {
		logf("worker %s: %v", cfg.Name, err)
	}
	return finished
}

// heartbeat extends the lease on a run every Lease/3 until ctx is cancelled
// (the run ended). Three beats per lease, so one slow or failed beat doesn't
// lose the run. If the worker crashes, the beats simply stop and the lease
// runs out: nobody has to detect the crash.
//
// If a beat finds the run is no longer ours, it calls lost (presses the run's
// stop button) and returns.
func heartbeat(ctx context.Context, pool *pgxpool.Pool, cfg WorkerConfig, runID int64,
	lost func(), logf func(format string, args ...any)) {
	ticker := time.NewTicker(cfg.Lease / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := store.ExtendLease(ctx, pool, runID, cfg.Name, cfg.Lease)
			if err != nil && ctx.Err() == nil {
				logf("worker %s: heartbeat run %d: %v", cfg.Name, runID, err) // next beat may work
			}
			if err == nil && !ok {
				// Another worker owns the run now: stop our own work on it.
				logf("worker %s: lost the lease on run %d", cfg.Name, runID)
				lost()
				return
			}
		}
	}
}
