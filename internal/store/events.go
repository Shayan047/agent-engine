// Package store reads and writes a run's event history (the engine's notebook).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrConflict means another writer already saved this event number for this
// run. The caller's view of the history is stale: it must stop, not retry blindly.
var ErrConflict = errors.New("store: event seq already taken by another writer")

// DBTX is "anything that can run a write": both *pgxpool.Pool and pgx.Tx
// have this exact Exec method, so either can be passed in. The CALLER decides:
// pass the pool for a single write (saved immediately), or a transaction when
// this write must land together with others (saved at COMMIT).
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Event is one row of a run's append-only history.
type Event struct {
	RunID     int64
	Seq       int             // 1, 2, 3... within the run
	Type      string          // e.g. "RunStarted", "StepCompleted"
	Payload   json.RawMessage // raw JSON, decoded by whoever needs it
	CreatedAt time.Time
}

// AppendEvent saves event number seq for a run.
//
// The caller passes seq = (number of events it has read) + 1. That is
// optimistic concurrency: no lock up front; if two writers both think
// they're writing #3, the (run_id, seq) primary key lets exactly one win.
func AppendEvent(ctx context.Context, conn DBTX, runID int64, seq int, typ string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("store: encode payload: %w", err)
	}

	_, err = conn.Exec(ctx,
		`INSERT INTO events (run_id, seq, type, payload) VALUES ($1, $2, $3, $4)`,
		runID, seq, typ, data)

	// 23505 = unique_violation: someone else already wrote this (run_id, seq).
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("store: append event: %w", err)
	}
	return nil
}

// LoadHistory returns all events of a run, oldest first. Replay reads this.
func LoadHistory(ctx context.Context, pool *pgxpool.Pool, runID int64) ([]Event, error) {
	rows, err := pool.Query(ctx,
		`SELECT run_id, seq, type, payload, created_at
		   FROM events WHERE run_id = $1 ORDER BY seq`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: load history: %w", err)
	}
	// Copies each row's columns, in order, into an Event.
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Event])
}
