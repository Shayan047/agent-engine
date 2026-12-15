package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// uniqueKey makes an idempotency key no earlier test run has used: the test
// database keeps its rows between runs, so a fixed key would find old runs.
func uniqueKey(t *testing.T) string {
	return fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
}

func TestStartRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	runID, err := StartRun(ctx, pool, uniqueKey(t), "refund", map[string]int{"order_id": 123})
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

// 10 retries of the SAME request arrive at the same moment (the shop timed
// out and retried while the first was still in flight). With the UNIQUE key
// deciding inside Postgres, all 10 get the same run id: one run, one
// RunStarted, so one refund. With "SELECT first, insert if missing" several
// of them would see "missing" and create their own run.
func TestStartRunSameKeySameRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	key := uniqueKey(t)

	ids := make([]int64, 10)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := StartRun(ctx, pool, key, "refund", map[string]int{"order_id": 123})
			if err != nil {
				t.Error(err)
			}
			ids[i] = id // each goroutine writes only its own slot: no clash
		}()
	}
	wg.Wait()

	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("ids = %v, want all the same", ids)
		}
	}
	var runs, events int
	pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE idempotency_key = $1`, key).Scan(&runs)
	pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE run_id = $1`, ids[0]).Scan(&events)
	if runs != 1 || events != 1 {
		t.Fatalf("%d runs and %d events for one key; want 1 and 1", runs, events)
	}

	// A DIFFERENT request (another order) is never blocked by this key.
	other, err := StartRun(ctx, pool, key+"-other-order", "refund", map[string]int{"order_id": 456})
	if err != nil || other == ids[0] {
		t.Fatalf("different key: id %d, err %v; want a new run", other, err)
	}
}

// The four cases of a key clash:
//
//	same key, same request       → the existing run (a retry)
//	same key, different request  → ErrKeyReused (a caller bug)
//	different key, any request   → a new run (a new intent)
func TestStartRunKeyReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	key := uniqueKey(t)

	first, err := StartRun(ctx, pool, key, "refund", json.RawMessage(`{"order_id": 123,  "amount": 50}`))
	if err != nil {
		t.Fatal(err)
	}

	// Retry: same data, different key order and spacing → still the same request.
	retry, err := StartRun(ctx, pool, key, "refund", json.RawMessage(`{"amount":50,"order_id":123}`))
	if err != nil || retry != first {
		t.Fatalf("retry: id %d, err %v; want run %d", retry, err, first)
	}

	// Same key, different input or different agent → refused.
	if _, err := StartRun(ctx, pool, key, "refund", json.RawMessage(`{"order_id": 124, "amount": 50}`)); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("different input: err = %v, want ErrKeyReused", err)
	}
	if _, err := StartRun(ctx, pool, key, "email", json.RawMessage(`{"order_id": 123, "amount": 50}`)); !errors.Is(err, ErrKeyReused) {
		t.Fatalf("different agent: err = %v, want ErrKeyReused", err)
	}

	// Different key, same request → a second, separate run (e.g. a 2nd refund).
	second, err := StartRun(ctx, pool, key+"-2nd-refund", "refund", json.RawMessage(`{"order_id": 123, "amount": 50}`))
	if err != nil || second == first {
		t.Fatalf("new key: id %d, err %v; want a new run", second, err)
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
	if err := AppendEvent(ctx, tx, runID, 0, 1, "RunStarted", map[string]any{}); err != nil {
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
