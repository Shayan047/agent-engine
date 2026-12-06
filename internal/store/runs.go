package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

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
