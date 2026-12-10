package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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

// OutboxRow is one "please deliver this" request.
type OutboxRow struct {
	ID      int64
	Payload json.RawMessage
}

// PendingOutbox returns up to limit rows of one kind not delivered yet, oldest first.
func PendingOutbox(ctx context.Context, pool *pgxpool.Pool, kind string, limit int) ([]OutboxRow, error) {
	rows, err := pool.Query(ctx,
		`SELECT id, payload FROM outbox WHERE kind = $1 AND sent_at IS NULL ORDER BY id LIMIT $2`,
		kind, limit)
	if err != nil {
		return nil, fmt.Errorf("store: pending outbox: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[OutboxRow])
}

// MarkSent records that a row was delivered. "AND sent_at IS NULL" keeps the
// first timestamp, but note what it can NOT do: undo a second delivery.
func MarkSent(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	_, err := pool.Exec(ctx, `UPDATE outbox SET sent_at = now() WHERE id = $1 AND sent_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("store: mark outbox %d sent: %w", id, err)
	}
	return nil
}
