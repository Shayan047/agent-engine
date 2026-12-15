package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrRunFinished means the run is already completed or failed: nothing to do.
var ErrRunFinished = errors.New("engine: run already finished")

// AgentFunc is an agent's code: it calls Step for each step, top to bottom.
type AgentFunc func(ctx context.Context, r *Run) error

// Execute runs (or resumes) an agent for one run, then records how it ended:
//
//	no error          → RunCompleted, status "completed"
//	ErrNonDeterminism → RunFailed,    status "failed"  (permanent: retrying fails the same way)
//	any other error   → nothing; stays "running"       (temporary: a later execution retries)
//
// fence is the token from the worker's claim (0 for a run never claimed):
// every save shows it, and once another worker has claimed the run, saves
// fail with store.ErrFenced.
func Execute(ctx context.Context, pool *pgxpool.Pool, runID, fence int64, agent AgentFunc) error {
	status, err := store.RunStatus(ctx, pool, runID)
	if err != nil {
		return err
	}
	if status != "running" {
		return fmt.Errorf("%w: run %d is %s", ErrRunFinished, runID, status)
	}

	r, err := Resume(ctx, pool, runID)
	if err != nil {
		return err
	}
	r.fence = fence
	agentErr := agent(ctx, r)

	switch {
	case agentErr == nil:
		return finished(store.FinishRun(ctx, pool, runID, fence, r.lastSeq+1, "completed", map[string]any{}))
	case errors.Is(agentErr, ErrNonDeterminism):
		reason := map[string]string{"reason": agentErr.Error()}
		if err := store.FinishRun(ctx, pool, runID, fence, r.lastSeq+1, "failed", reason); err != nil {
			return finished(err)
		}
		return agentErr
	default:
		return agentErr // temporary failure: leave the run "running"
	}
}

// finished turns "someone already finished this run" (0 rows updated) into
// ErrRunFinished, so a worker can recognise it and calmly move on.
func finished(err error) error {
	if errors.Is(err, store.ErrNotRunning) {
		return fmt.Errorf("%w: %v", ErrRunFinished, err)
	}
	return err
}
