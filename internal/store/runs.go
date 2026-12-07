package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotRunning means the run is already completed or failed.
var ErrNotRunning = errors.New("store: run is not running")

// RunRef is what a worker needs to pick a run up: its id and which agent runs it.
type RunRef struct {
	ID    int64
	Agent string
}

// ListRunning returns every unfinished run, oldest first. The worker polls this.
func ListRunning(ctx context.Context, pool *pgxpool.Pool) ([]RunRef, error) {
	rows, err := pool.Query(ctx, `SELECT id, agent FROM runs WHERE status = 'running' ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list running: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[RunRef])
}

// StartRun creates a run and writes its first event ("RunStarted"), and
// returns the run id: the tracking number the caller gets back.
//
// Both writes happen in ONE transaction. Without it, a crash between them
// would leave a "running" run with an empty history: a diary with no first
// page that a worker would pick up but could never make progress on.
func StartRun(ctx context.Context, pool *pgxpool.Pool, agent string, input any) (int64, error) {
	data, err := json.Marshal(input)
	if err != nil {
		return 0, fmt.Errorf("store: encode input: %w", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: begin: %w", err)
	}
	defer tx.Rollback(ctx) // crash or error before Commit → both writes vanish

	// Write 1: the run row. Postgres picks the id (e.g. 42).
	var runID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO runs (agent, input) VALUES ($1, $2) RETURNING id`,
		agent, data).Scan(&runID)
	if err != nil {
		return 0, fmt.Errorf("store: insert run: %w", err)
	}

	// Write 2: event #1. We pass tx (not pool), so this write rides on the
	// same transaction and becomes visible only together with write 1.
	if err := AppendEvent(ctx, tx, runID, 1, "RunStarted", input); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit: %w", err)
	}
	return runID, nil
}

// RunStatus returns a run's status: "running", "completed" or "failed".
func RunStatus(ctx context.Context, pool *pgxpool.Pool, runID int64) (string, error) {
	var status string
	err := pool.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1`, runID).Scan(&status)
	if err != nil {
		return "", fmt.Errorf("store: run %d status: %w", runID, err)
	}
	return status, nil
}

// FinishRun writes the run's final event and updates runs.status, in ONE
// transaction, so the diary (events) and the quick-lookup summary (status)
// can never disagree. status is "completed" (event RunCompleted) or
// "failed" (event RunFailed). seq is the next free event number.
func FinishRun(ctx context.Context, pool *pgxpool.Pool, runID int64, seq int, status string, payload any) error {
	eventType := map[string]string{"completed": "RunCompleted", "failed": "RunFailed"}[status]
	if eventType == "" {
		return fmt.Errorf("store: finish run: bad status %q", status)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := AppendEvent(ctx, tx, runID, seq, eventType, payload); err != nil {
		return err
	}
	// "AND status = 'running'": a run can only be finished once.
	tag, err := tx.Exec(ctx,
		`UPDATE runs SET status = $2 WHERE id = $1 AND status = 'running'`, runID, status)
	if err != nil {
		return fmt.Errorf("store: update status: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: run %d", ErrNotRunning, runID)
	}
	return tx.Commit(ctx)
}
