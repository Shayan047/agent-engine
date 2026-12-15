// Package testutil holds small helpers shared by tests in several packages.
package testutil

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// UniqueID returns a number no other caller will ever get, even a test
// running at the same instant in another process. Tests use it to make up
// order ids.
//
// Not the clock: on Windows time.Now() only moves every ~0.5ms, so two test
// programs starting together read the SAME "unique" nanosecond and share an
// order. A Postgres sequence hands each number out exactly once. We borrow the
// runs table's id counter: skipping a run id is harmless (ids have gaps anyway).
func UniqueID(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('runs', 'id'))`).Scan(&id); err != nil {
		t.Fatalf("unique id: %v", err)
	}
	return id
}
