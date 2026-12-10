package db

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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

// Five workers start at the same moment on a database with no tables yet.
// All five must start fine, and each migration must have run exactly once.
func TestMigrateManyWorkersAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := Connect(ctx, testURL())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()

	// An empty throwaway schema (a folder for tables) plays the fresh
	// database, so your real tables are never touched.
	schema := fmt.Sprintf("migrate_race_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.WithoutCancel(ctx), "DROP SCHEMA "+schema+" CASCADE")

	// One pool per worker, like five separate processes.
	workers := make([]*pgxpool.Pool, 5)
	for i := range workers {
		workers[i], err = Connect(ctx, testURL()+"&search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		defer workers[i].Close()
	}

	start := make(chan struct{}) // closing it releases all five together
	var wg sync.WaitGroup
	for i, pool := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := Migrate(ctx, pool); err != nil {
				t.Errorf("worker %d could not start: %v", i+1, err)
				return
			}
			t.Logf("worker %d started", i+1)
		}()
	}
	close(start)
	wg.Wait()

	files, _ := migrationFiles.ReadDir("migrations")
	var applied int
	if err := workers[0].QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d migration files, %d recorded as done", len(files), applied)
	if applied != len(files) {
		t.Errorf("%d migrations recorded, want %d", applied, len(files))
	}
}
