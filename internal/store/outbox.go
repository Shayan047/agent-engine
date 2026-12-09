package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// EnqueueOutbox writes a "please deliver this" row and returns its id.
//
// It takes a pgx.Tx, not the pool: an outbox row is only safe when it lands
// together with the step's event, so the signature makes "outside a
// transaction" impossible to write by accident.
func EnqueueOutbox(ctx context.Context, tx pgx.Tx, runID int64, kind string, payload any) (int64, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("store: encode outbox payload: %w", err)
	}
	var id int64
	err = tx.QueryRow(ctx,
		`INSERT INTO outbox (run_id, kind, payload) VALUES ($1, $2, $3) RETURNING id`,
		runID, kind, data).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: insert outbox row: %w", err)
	}
	return id, nil
}
