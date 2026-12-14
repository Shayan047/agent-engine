package store

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// newRuns starts n runs under an agent name of this test's own, so claims here
// never touch other runs in the database.
func newRuns(t *testing.T, ctx context.Context, pool *pgxpool.Pool, n int) (agent string, ids []int64) {
	agent = uniqueKey(t)
	for i := range n {
		id, err := StartRun(ctx, pool, fmt.Sprintf("%s-%d", agent, i), agent, map[string]int{"order_id": i})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return agent, ids
}

// Five workers race to claim 20 runs, as fast as they can. Every run must end
// up with exactly one worker: none claimed twice, none forgotten.
func TestClaimRunManyWorkers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	agent, ids := newRuns(t, ctx, pool, 20)

	claimed := make([][]int64, 5) // each worker's own list of runs
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range claimed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				run, ok, err := ClaimRun(ctx, pool, fmt.Sprintf("worker-%d", w+1), []string{agent}, time.Minute)
				if err != nil {
					t.Errorf("worker %d: %v", w+1, err)
				}
				if !ok {
					return // nothing left to claim
				}
				claimed[w] = append(claimed[w], run.ID)
			}
		}()
	}
	close(start)
	wg.Wait()

	times := map[int64]int{} // run id → how many workers got it
	total := 0
	for w, runs := range claimed {
		t.Logf("worker %d claimed %d runs", w+1, len(runs))
		total += len(runs)
		for _, id := range runs {
			times[id]++
		}
	}
	t.Logf("%d runs, %d claims", len(ids), total)
	for _, id := range ids {
		if times[id] != 1 {
			t.Errorf("run %d was claimed %d times, want exactly 1", id, times[id])
		}
	}
}

// Worker A is in the middle of claiming the first run (row locked, not
// committed). Worker B must not wait for A: it takes the second run at once.
func TestClaimRunSkipsLockedRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool := testPool(t)
	agent, ids := newRuns(t, ctx, pool, 2)

	tx, err := pool.Begin(ctx) // worker A, frozen halfway through its claim
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE`, ids[0]); err != nil {
		t.Fatal(err)
	}

	run, ok, err := ClaimRun(ctx, pool, "worker-b", []string{agent}, time.Minute)
	if err != nil || !ok {
		t.Fatalf("worker B got nothing: ok=%v err=%v", ok, err)
	}
	if run.ID != ids[1] {
		t.Errorf("worker B claimed run %d, want the second run %d", run.ID, ids[1])
	}
}

// Worker A claims a run and "crashes": it never comes back. While its lease
// lasts nobody gets the run; once it expires, five workers want it at the same
// moment and exactly one takes over.
func TestExpiredLeaseIsTakenOver(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)
	agent, ids := newRuns(t, ctx, pool, 1)

	const lease = time.Second
	if _, ok, err := ClaimRun(ctx, pool, "worker-a", []string{agent}, lease); err != nil || !ok {
		t.Fatalf("worker A got nothing: ok=%v err=%v", ok, err)
	}
	t.Logf("worker A claimed run %d for %s, then crashed", ids[0], lease)

	// Too early: the lease still protects A (it might be alive).
	if _, ok, err := ClaimRun(ctx, pool, "worker-b", []string{agent}, lease); err != nil || ok {
		t.Fatalf("worker B claimed a run that is still leased: ok=%v err=%v", ok, err)
	}
	t.Log("right away:         worker B asks → nothing to claim")

	time.Sleep(lease + 200*time.Millisecond)

	got := make([]bool, 5)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, ok, err := ClaimRun(ctx, pool, fmt.Sprintf("worker-%d", w+1), []string{agent}, time.Minute)
			if err != nil {
				t.Errorf("worker %d: %v", w+1, err)
			}
			got[w] = ok
		}()
	}
	close(start)
	wg.Wait()

	winners := 0
	for _, ok := range got {
		if ok {
			winners++
		}
	}
	t.Logf("after the lease:    5 workers ask → %d got it", winners)
	if winners != 1 {
		t.Errorf("%d workers took over the run, want exactly 1", winners)
	}
}
