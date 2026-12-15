package store

import (
	"context"
	"errors"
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

// A's lease expires while A is slow, and B claims the run. When A finally
// finishes and releases, it must NOT free B's claim: the run stays B's.
func TestReleaseOnlyIfStillMine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool := testPool(t)
	agent, ids := newRuns(t, ctx, pool, 1)
	mine := []string{agent}

	if _, ok, err := ClaimRun(ctx, pool, "worker-a", mine, 100*time.Millisecond); err != nil || !ok {
		t.Fatalf("worker A got nothing: ok=%v err=%v", ok, err)
	}
	time.Sleep(200 * time.Millisecond) // A is slow: its lease runs out
	if _, ok, err := ClaimRun(ctx, pool, "worker-b", mine, time.Minute); err != nil || !ok {
		t.Fatalf("worker B could not take over: ok=%v err=%v", ok, err)
	}

	// A finishes late and releases "its" run.
	if err := ReleaseRun(ctx, pool, ids[0], "worker-a", 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ClaimRun(ctx, pool, "worker-c", mine, time.Minute); err != nil || ok {
		t.Errorf("worker C claimed the run while B still holds it: ok=%v err=%v", ok, err)
	}
	var owner string
	pool.QueryRow(ctx, `SELECT claimed_by FROM runs WHERE id = $1`, ids[0]).Scan(&owner)
	t.Logf("after A's late release, the run belongs to %s", owner)

	// B's own release does free it.
	if err := ReleaseRun(ctx, pool, ids[0], "worker-b", 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ClaimRun(ctx, pool, "worker-c", mine, time.Minute); err != nil || !ok {
		t.Errorf("worker C could not claim after B released: ok=%v err=%v", ok, err)
	}
}

// A heartbeat extends only the caller's own lease: the owner gets true, a
// worker that lost the run gets false and changes nothing.
func TestExtendLeaseOnlyIfMine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool := testPool(t)
	agent, ids := newRuns(t, ctx, pool, 1)

	if _, ok, err := ClaimRun(ctx, pool, "worker-b", []string{agent}, time.Minute); err != nil || !ok {
		t.Fatalf("worker B got nothing: ok=%v err=%v", ok, err)
	}
	if ok, err := ExtendLease(ctx, pool, ids[0], "worker-b", time.Minute); err != nil || !ok {
		t.Errorf("owner's heartbeat: ok=%v err=%v, want true", ok, err)
	}
	if ok, err := ExtendLease(ctx, pool, ids[0], "worker-a", time.Minute); err != nil || ok {
		t.Errorf("non-owner's heartbeat: ok=%v err=%v, want false", ok, err)
	}
}

// A claims (token n), freezes past its lease, and B claims (token n+1). A's
// late save with its old token must be refused and leave nothing behind; B's
// save with the current token goes in.
func TestStaleFenceIsRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool := testPool(t)
	agent, ids := newRuns(t, ctx, pool, 1)
	mine := []string{agent}

	a, ok, err := ClaimRun(ctx, pool, "worker-a", mine, 100*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("worker A got nothing: ok=%v err=%v", ok, err)
	}
	time.Sleep(200 * time.Millisecond) // A is frozen: its lease runs out
	b, ok, err := ClaimRun(ctx, pool, "worker-b", mine, time.Minute)
	if err != nil || !ok {
		t.Fatalf("worker B could not take over: ok=%v err=%v", ok, err)
	}
	t.Logf("A holds token %d, B holds token %d", a.Fence, b.Fence)
	if b.Fence != a.Fence+1 {
		t.Fatalf("B's token = %d, want A's + 1 = %d", b.Fence, a.Fence+1)
	}

	// A wakes up and saves step #2 with its old token.
	err = AppendEvent(ctx, pool, ids[0], a.Fence, 2, "StepCompleted", map[string]string{"decide": "deny"})
	if !errors.Is(err, ErrFenced) {
		t.Fatalf("A's stale save: err = %v, want ErrFenced", err)
	}
	// B saves step #2 with the current token: the place is still free.
	if err := AppendEvent(ctx, pool, ids[0], b.Fence, 2, "StepCompleted", map[string]string{"decide": "approve"}); err != nil {
		t.Fatalf("B's save: %v", err)
	}
	var saved string
	pool.QueryRow(ctx, `SELECT payload->>'decide' FROM events WHERE run_id = $1 AND seq = 2`, ids[0]).Scan(&saved)
	if saved != "approve" {
		t.Errorf("step #2 = %q, want B's \"approve\"", saved)
	}
}
