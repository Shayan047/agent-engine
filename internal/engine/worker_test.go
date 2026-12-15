package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
)

// The worker finds runs nobody told it about, completes them, and retries a
// run whose step failed temporarily on a later pass.
func TestWorkerPicksUpAndRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	// A unique agent name, so this worker ignores runs other tests create.
	agentName := fmt.Sprintf("worker-test-%d", time.Now().UnixNano())
	var emailAttempts atomic.Int32 // shared between goroutines, so atomic
	agent := func(ctx context.Context, r *Run) error {
		if _, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) { return "approve", nil }); err != nil {
			return err
		}
		_, err := Step(ctx, r, "email", func(context.Context, string) (bool, error) {
			if emailAttempts.Add(1) == 1 {
				return false, errors.New("mail server down") // first try fails
			}
			return true, nil
		})
		return err
	}

	runA, _ := store.StartRun(ctx, pool, agentName+"-order-1", agentName, map[string]int{"order_id": 1})
	runB, _ := store.StartRun(ctx, pool, agentName+"-order-2", agentName, map[string]int{"order_id": 2})

	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		RunWorker(workerCtx, pool, Registry{agentName: agent},
			WorkerConfig{Name: "worker-test", Lease: 5 * time.Second, PollEvery: 20 * time.Millisecond}, t.Logf)
		close(done)
	}()

	// Wait until both runs are completed (or give up).
	for {
		a, _ := store.RunStatus(ctx, pool, runA)
		b, _ := store.RunStatus(ctx, pool, runB)
		if a == "completed" && b == "completed" {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("timed out: run A %s, run B %s", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopWorker()
	<-done // the worker returns once told to stop

	// One email failed once and was retried on a later pass: 3 attempts in total.
	if n := emailAttempts.Load(); n != 3 {
		t.Fatalf("email attempts = %d, want 3", n)
	}
}

// Two workers, six runs, every step slow enough that both are busy at once.
// Each run must be executed by exactly ONE worker: its work done once.
func TestTwoWorkersShareRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := testPool(t)
	agentName := fmt.Sprintf("share-test-%d", time.Now().UnixNano())

	var mu sync.Mutex
	doneBy := map[int64][]string{} // run id → every worker that did its work

	// Each worker gets its own copy of the agent, which records its name.
	agentFor := func(worker string) AgentFunc {
		return func(ctx context.Context, r *Run) error {
			_, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) {
				mu.Lock()
				doneBy[r.ID] = append(doneBy[r.ID], worker)
				mu.Unlock()
				time.Sleep(100 * time.Millisecond) // a slow LLM call
				return "approve", nil
			})
			return err
		}
	}

	var runs []int64
	for i := range 6 {
		id, err := store.StartRun(ctx, pool, fmt.Sprintf("%s-%d", agentName, i), agentName, map[string]int{"order_id": i})
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, id)
	}

	workerCtx, stopWorkers := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, name := range []string{"worker-a", "worker-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			RunWorker(workerCtx, pool, Registry{agentName: agentFor(name)},
				WorkerConfig{Name: name, Lease: 5 * time.Second, PollEvery: 20 * time.Millisecond}, t.Logf)
		}()
	}
	for _, id := range runs { // wait until all six are completed
		for status, _ := store.RunStatus(ctx, pool, id); status != "completed"; status, _ = store.RunStatus(ctx, pool, id) {
			if ctx.Err() != nil {
				t.Fatalf("run %d: timed out, status %q", id, status)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	stopWorkers()
	wg.Wait()

	perWorker := map[string]int{}
	for _, id := range runs {
		t.Logf("run %d: work done by %v", id, doneBy[id])
		if len(doneBy[id]) != 1 {
			t.Errorf("run %d: work done %d times, want exactly 1", id, len(doneBy[id]))
		}
		for _, w := range doneBy[id] {
			perWorker[w]++
		}
	}
	t.Logf("worker-a did %d runs, worker-b did %d runs", perWorker["worker-a"], perWorker["worker-b"])
}

// One step takes 1s, more than three times the 300ms lease. Heartbeats keep
// the lease alive, so the second worker never takes the run over: the step's
// work runs exactly once.
func TestHeartbeatKeepsLongRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	agentName := fmt.Sprintf("heartbeat-test-%d", time.Now().UnixNano())

	var mu sync.Mutex
	var doneBy []string // every worker that started the slow step
	agentFor := func(worker string) AgentFunc {
		return func(ctx context.Context, r *Run) error {
			_, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) {
				mu.Lock()
				doneBy = append(doneBy, worker)
				mu.Unlock()
				time.Sleep(time.Second) // a slow LLM call, longer than the lease
				return "approve", nil
			})
			return err
		}
	}
	id, err := store.StartRun(ctx, pool, agentName, agentName, map[string]int{"order_id": 1})
	if err != nil {
		t.Fatal(err)
	}

	workerCtx, stopWorkers := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, name := range []string{"worker-a", "worker-b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			RunWorker(workerCtx, pool, Registry{agentName: agentFor(name)},
				WorkerConfig{Name: name, Lease: 300 * time.Millisecond, PollEvery: 20 * time.Millisecond}, t.Logf)
		}()
	}
	for status, _ := store.RunStatus(ctx, pool, id); status != "completed"; status, _ = store.RunStatus(ctx, pool, id) {
		if ctx.Err() != nil {
			t.Fatalf("timed out, status %q", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopWorkers()
	wg.Wait()

	t.Logf("slow step started by %v", doneBy)
	if len(doneBy) != 1 {
		t.Errorf("slow step ran %d times, want exactly 1", len(doneBy))
	}
}

// Worker A "freezes" in the first step, and meanwhile worker B takes the run.
// When A's heartbeat finds out, A must stop: its first step isn't saved and
// the refund step never runs. (B is played by hand, so timing can't flake.)
func TestLostLeaseStopsRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	agentName := fmt.Sprintf("lost-lease-test-%d", time.Now().UnixNano())

	var refunds atomic.Int32
	agent := func(ctx context.Context, r *Run) error {
		if _, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) {
			// While A is frozen, its lease runs out and B claims the run.
			if _, err := pool.Exec(ctx, `UPDATE runs SET claimed_by = 'worker-b',
				lease_expires_at = now() + interval '1 minute' WHERE id = $1`, r.ID); err != nil {
				return "", err
			}
			time.Sleep(300 * time.Millisecond) // A wakes up; its next beat (every 100ms) finds the run gone
			return "approve", nil
		}); err != nil {
			return err
		}
		_, err := Step(ctx, r, "refund", func(context.Context, string) (string, error) {
			refunds.Add(1)
			return "re_1", nil
		})
		return err
	}

	id, err := store.StartRun(ctx, pool, agentName, agentName, map[string]int{"order_id": 1})
	if err != nil {
		t.Fatal(err)
	}
	run, ok, err := store.ClaimRun(ctx, pool, "worker-a", []string{agentName}, 300*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("worker A got nothing: ok=%v err=%v", ok, err)
	}
	work(ctx, pool, Registry{agentName: agent},
		WorkerConfig{Name: "worker-a", Lease: 300 * time.Millisecond, PollEvery: 20 * time.Millisecond}, run, t.Logf)

	if n := refunds.Load(); n != 0 {
		t.Errorf("A ran the refund step %d times after losing the run, want 0", n)
	}
	history, _ := store.LoadHistory(ctx, pool, id)
	for _, e := range history {
		if e.Type == "StepCompleted" {
			t.Errorf("A saved step #%d after losing the run", e.Seq)
		}
	}
	var owner string
	pool.QueryRow(ctx, `SELECT claimed_by FROM runs WHERE id = $1`, id).Scan(&owner)
	if owner != "worker-b" {
		t.Errorf("run belongs to %q, want worker-b", owner)
	}
}
