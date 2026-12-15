package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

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

// ClaimOutbox claims up to limit rows of one kind that are not delivered yet
// and not claimed by another sender, for claimFor, and returns them oldest
// first. Same idea as ClaimRun: find and mark in ONE statement, and skip rows
// another sender is claiming right now, so no two senders get the same row.
//
// A claim expires: if this sender crashes, the rows come back after claimFor.
// It must be longer than one pass takes, or another sender may deliver the
// last rows of a slow pass a second time (still at-least-once, never lost).
func ClaimOutbox(ctx context.Context, pool *pgxpool.Pool, kind string, limit int, claimFor time.Duration) ([]OutboxRow, error) {
	rows, err := pool.Query(ctx,
		`UPDATE outbox SET claimed_until = now() + $3::interval
		  WHERE id IN (SELECT id FROM outbox
		                WHERE kind = $1 AND sent_at IS NULL
		                  AND (claimed_until IS NULL OR claimed_until < now())
		                ORDER BY id LIMIT $2
		                FOR UPDATE SKIP LOCKED)
		 RETURNING id, payload`,
		kind, limit, claimFor)
	if err != nil {
		return nil, fmt.Errorf("store: claim outbox: %w", err)
	}
	claimed, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OutboxRow])
	if err != nil {
		return nil, fmt.Errorf("store: claim outbox: %w", err)
	}
	// UPDATE … RETURNING has no order: sort, so emails go out oldest first.
	slices.SortFunc(claimed, func(a, b OutboxRow) int { return cmp.Compare(a.ID, b.ID) })
	return claimed, nil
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
