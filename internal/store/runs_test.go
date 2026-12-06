package store

import (
	"context"
	"testing"
	"time"
)

func TestStartRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	runID, err := StartRun(ctx, pool, "refund", map[string]int{"order_id": 123})
	if err != nil {
		t.Fatal(err)
	}

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1`, runID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "running" {
		t.Fatalf("status = %q, want running", status)
	}

	history, err := LoadHistory(ctx, pool, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Seq != 1 || history[0].Type != "RunStarted" {
		t.Fatalf("history = %+v, want exactly [#1 RunStarted]", history)
	}
}

// Proves AppendEvent really joins a transaction when given one: we do both
// writes, then "crash" before COMMIT (Rollback is what Postgres does when
// our process dies mid-transaction). Neither the run nor the event may exist.
func TestAppendEventJoinsTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var runID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO runs (agent, input) VALUES ('refund', '{}') RETURNING id`).Scan(&runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendEvent(ctx, tx, runID, 1, "RunStarted", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	tx.Rollback(ctx) // 💥 crash before COMMIT

	var runs, events int
	pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE id = $1`, runID).Scan(&runs)
	pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE run_id = $1`, runID).Scan(&events)
	if runs != 0 || events != 0 {
		t.Fatalf("after rollback: %d runs, %d events; want 0 and 0", runs, events)
	}
}
