package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testPool connects to the docker Postgres and makes sure the tables exist.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = db.DefaultURL
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

// newRun inserts a fresh run so each test has its own clean history.
func newRun(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(context.Background(),
		`INSERT INTO runs (agent, input) VALUES ('refund', '{"order_id": 123}') RETURNING id`).Scan(&id)
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}
	return id
}

func TestAppendAndLoadHistory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	runID := newRun(t, pool)

	if err := AppendEvent(ctx, pool, runID, 0, 1, "RunStarted", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	step := map[string]string{"step": "decide", "result": "approve"}
	if err := AppendEvent(ctx, pool, runID, 0, 2, "StepCompleted", step); err != nil {
		t.Fatal(err)
	}

	history, err := LoadHistory(ctx, pool, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].Type != "RunStarted" || history[1].Type != "StepCompleted" {
		t.Fatalf("wrong history: %+v", history)
	}

	// The saved answer comes back exactly: this is what replay will reuse.
	var got map[string]string
	if err := json.Unmarshal(history[1].Payload, &got); err != nil {
		t.Fatal(err)
	}
	if got["result"] != "approve" {
		t.Fatalf("payload = %v", got)
	}
}

// Ten "workers" race to save event #2 for the same run. Exactly one must win.
func TestAppendEventConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	runID := newRun(t, pool)
	if err := AppendEvent(ctx, pool, runID, 0, 1, "RunStarted", map[string]any{}); err != nil {
		t.Fatal(err)
	}

	const workers = 10
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) { // each one runs at the same time as the others
			defer wg.Done()
			errs[i] = AppendEvent(ctx, pool, runID, 0, 2, "StepCompleted",
				map[string]int{"worker": i})
		}(i)
	}
	wg.Wait() // block until all ten have finished

	wins, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if wins != 1 || conflicts != workers-1 {
		t.Fatalf("wins=%d conflicts=%d, want 1 and %d", wins, conflicts, workers-1)
	}

	history, _ := LoadHistory(ctx, pool, runID)
	if len(history) != 2 {
		t.Fatalf("history has %d events, want 2", len(history))
	}
}
