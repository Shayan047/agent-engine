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

// ErrFenced means the run was claimed again since this writer claimed it: the
// writer's fencing token is stale, so it no longer owns the run and may not save.
var ErrFenced = errors.New("store: run was claimed by another worker (stale fencing token)")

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

// AppendEvent saves event number seq for a run, if fence is the run's
// current fencing token (0 for a run that was never claimed).
//
// The caller passes seq = (number of events it has read) + 1. That is
// optimistic concurrency: no lock up front; if two writers both think
// they're writing #3, the (run_id, seq) primary key lets exactly one win.
//
// The fence check is part of the same INSERT, never a separate "is it still
// mine?" query first (that answer could be stale by the time we insert).
// FOR SHARE locks the run's row while we insert: a claim happening at the same
// moment waits for us, or we wait for it and Postgres re-checks the fence on
// the new row. A stale token matches no row → nothing inserted → ErrFenced.
func AppendEvent(ctx context.Context, conn DBTX, runID, fence int64, seq int, typ string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("store: encode payload: %w", err)
	}

	tag, err := conn.Exec(ctx,
		`INSERT INTO events (run_id, seq, type, payload)
		 SELECT id, $2, $3, $4 FROM runs WHERE id = $1 AND fence = $5
		 FOR SHARE`,
		runID, seq, typ, data, fence)

	// 23505 = unique_violation: someone else already wrote this (run_id, seq).
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("store: append event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: run %d, token %d", ErrFenced, runID, fence)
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
