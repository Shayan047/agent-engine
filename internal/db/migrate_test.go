package db

import (
	"context"
	"testing"
	"time"
)

func TestMigrate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := Connect(ctx, testURL())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	// Twice on purpose: the second call must skip 001, not fail with
	// "table runs already exists". That's what happens on every restart.
	for i := 1; i <= 2; i++ {
		if err := Migrate(ctx, pool); err != nil {
			t.Fatalf("Migrate call %d: %v", i, err)
		}
	}

	// Use the tables inside a transaction we roll back, so the test
	// leaves no rows behind in your database.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	var runID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO runs (agent, input) VALUES ('refund', '{"order_id": 123}') RETURNING id`).Scan(&runID)
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}

	insertEvent := `INSERT INTO events (run_id, seq, type, payload) VALUES ($1, 1, 'RunStarted', '{}')`
	if _, err := tx.Exec(ctx, insertEvent, runID); err != nil {
		t.Fatalf("first event: %v", err)
	}
	// Same run, same seq: the primary key must refuse it.
	if _, err := tx.Exec(ctx, insertEvent, runID); err == nil {
		t.Fatal("expected duplicate (run_id, seq) to be rejected")
	}
}
