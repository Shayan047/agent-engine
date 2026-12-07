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

// RunWorker polls for unfinished runs and executes each one, until ctx is
// cancelled. New runs are picked up on the next pass, finished runs drop out
// of the query, and temporarily failed runs are simply tried again next pass.
//
// Stage 1: run ONLY ONE worker. Two would both pick the same run and both
// execute it (double refund); leases fix that in stage 3.
func RunWorker(ctx context.Context, pool *pgxpool.Pool, agents Registry,
	pollEvery time.Duration, logf func(format string, args ...any)) {
	for {
		runs, err := store.ListRunning(ctx, pool)
		if err != nil && ctx.Err() == nil {
			logf("worker: list runs: %v (will retry)", err) // e.g. Postgres restarting
		}
		for _, run := range runs {
			agent, ok := agents[run.Agent]
			if !ok {
				continue // not our agent (or another program's runs): leave it alone
			}
			logf("worker: executing run %d (%s)", run.ID, run.Agent)
			err := Execute(ctx, pool, run.ID, agent)
			switch {
			case err == nil:
				logf("worker: run %d completed", run.ID)
			case errors.Is(err, ErrRunFinished):
				// already finished by someone else: nothing to do
			default:
				// failed for good (non-determinism) or temporary (retried next pass)
				logf("worker: run %d: %v", run.ID, err)
			}
		}

		// Wait for the next pass, or stop if we were told to.
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollEvery):
		}
	}
}
