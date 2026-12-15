package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotRunning means the run is already completed or failed.
var ErrNotRunning = errors.New("store: run is not running")

// ErrKeyReused means an idempotency key came back with a DIFFERENT request
// (other agent or input): a caller bug, not a retry.
var ErrKeyReused = errors.New("store: idempotency key reused for a different request")

// RunRef is what a worker needs to pick a run up: its id and which agent runs it.
type RunRef struct {
	ID    int64
	Agent string
	Fence int64 // this claim's fencing token: every save must show it (see AppendEvent)
}

// ReleaseRun ends worker's lease on a run early: the run becomes claimable
// again after `after` (0 = right away). claimed_by keeps the last worker's
// name, for anyone looking at the table; whether a run is free is decided by
// the lease alone.
//
// "AND claimed_by = worker": release only a run that is STILL ours. If our
// lease expired while we were slow and B claimed the run, the row now says B,
// nothing is updated, and B's claim stays intact. Without the check we would
// end B's lease and a third worker could grab the run while B works on it.
func ReleaseRun(ctx context.Context, pool *pgxpool.Pool, runID int64, worker string, after time.Duration) error {
	_, err := pool.Exec(ctx,
		`UPDATE runs SET lease_expires_at = now() + $3::interval
		  WHERE id = $1 AND claimed_by = $2`,
		runID, worker, after)
	if err != nil {
		return fmt.Errorf("store: release run %d: %w", runID, err)
	}
	return nil
}

// ExtendLease is a heartbeat: "still working on it, push my lease forward".
// It returns false if the run is no longer ours (our lease expired and another
// worker claimed it). Same "AND claimed_by = worker" as ReleaseRun: we may
// only extend our OWN claim, never stretch someone else's.
func ExtendLease(ctx context.Context, pool *pgxpool.Pool, runID int64, worker string, lease time.Duration) (bool, error) {
	tag, err := pool.Exec(ctx,
		`UPDATE runs SET lease_expires_at = now() + $3::interval
		  WHERE id = $1 AND claimed_by = $2`,
		runID, worker, lease)
	if err != nil {
		return false, fmt.Errorf("store: extend lease on run %d: %w", runID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// ClaimRun marks the oldest free run as worker's own for the length of lease,
// and returns it. ok is false when there is nothing to claim.
//
// A run is free if nobody claimed it, or if the claim's lease has expired.
// Nobody has to notice that a worker died: its lease simply runs out. (A
// worker that is only SLOW looks the same from here: see heartbeats, 3.5.)
//
// Only runs of the given agents are considered: claiming a run whose code
// this worker doesn't have would keep it from the workers that do.
//
// Finding and marking are ONE statement. Two statements ("find a free run",
// then "mark it") would let two workers find the same run before either marks it.
func ClaimRun(ctx context.Context, pool *pgxpool.Pool, worker string, agents []string, lease time.Duration) (run RunRef, ok bool, err error) {
	// FOR UPDATE:  lock the row while picking it, so nobody else can pick it.
	// SKIP LOCKED: a row someone else is claiming right now is passed over,
	//              instead of waiting in line while other runs sit free.
	// The lock ends with this statement; claimed_by + lease_expires_at are
	// what keep later workers away.
	// now() is Postgres's clock, for setting AND checking the expiry. Workers'
	// own clocks can disagree; with one clock there is nothing to disagree about.
	err = pool.QueryRow(ctx,
		`UPDATE runs SET claimed_by = $1, lease_expires_at = now() + $3::interval,
		                 fence = fence + 1 -- a new token: the previous owner's is now stale
		  WHERE id = (SELECT id FROM runs
		               WHERE status = 'running' AND agent = ANY($2)
		                 AND (claimed_by IS NULL OR lease_expires_at < now())
		               ORDER BY id LIMIT 1
		               FOR UPDATE SKIP LOCKED)
		 RETURNING id, agent, fence`,
		worker, agents, lease).Scan(&run.ID, &run.Agent, &run.Fence)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunRef{}, false, nil // every run is finished, claimed or locked
	}
	if err != nil {
		return RunRef{}, false, fmt.Errorf("store: claim run: %w", err)
	}
	return run, true, nil
}

// StartRun creates a run and writes its first event ("RunStarted"), and
// returns the run id: the tracking number the caller gets back.
//
// key is the caller's idempotency key. If a run with this key already exists
// (the caller is retrying because our reply got lost), nothing is created and
// the EXISTING run's id is returned, so a retry can never start a second refund.
//
// Both writes happen in ONE transaction. Without it, a crash between them
// would leave a "running" run with an empty history: a diary with no first
// page that a worker would pick up but could never make progress on.
func StartRun(ctx context.Context, pool *pgxpool.Pool, key, agent string, input any) (int64, error) {
	if key == "" {
		return 0, errors.New("store: start run: idempotency key is required")
	}
	data, err := json.Marshal(input)
	if err != nil {
		return 0, fmt.Errorf("store: encode input: %w", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("store: begin: %w", err)
	}
	defer tx.Rollback(ctx) // crash or error before Commit → both writes vanish

	// Write 1: the run row. Postgres picks the id (e.g. 42).
	//
	// We do NOT "SELECT first, insert if missing": two retries arriving
	// together would both see "missing" and both insert. Instead the UNIQUE
	// key decides inside Postgres: check + write are one action, and a
	// same-key insert in flight makes us wait for it to commit or roll back.
	// Key already taken → DO NOTHING → no row comes back.
	var runID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO runs (idempotency_key, agent, input) VALUES ($1, $2, $3)
		 ON CONFLICT (idempotency_key) DO NOTHING
		 RETURNING id`,
		key, agent, data).Scan(&runID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The key is taken. A real retry carries the same request (agent +
		// input); a different one means the caller reused a key by mistake,
		// and quietly returning the old run would hide that (order 124 would
		// never be refunded). JSONB "=" ignores key order and spacing.
		var sameRequest bool
		err = tx.QueryRow(ctx,
			`SELECT id, agent = $2 AND input = $3 FROM runs WHERE idempotency_key = $1`,
			key, agent, data).Scan(&runID, &sameRequest)
		if err != nil {
			return 0, fmt.Errorf("store: find run for key %q: %w", key, err)
		}
		if !sameRequest {
			return 0, fmt.Errorf("%w: key %q belongs to run %d", ErrKeyReused, key, runID)
		}
		// A retry: hand back the existing run. Nothing was written, so the
		// deferred Rollback just ends the transaction.
		return runID, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: insert run: %w", err)
	}

	// Write 2: event #1. We pass tx (not pool), so this write rides on the
	// same transaction and becomes visible only together with write 1.
	if err := AppendEvent(ctx, tx, runID, 0, 1, "RunStarted", input); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit: %w", err)
	}
	return runID, nil
}

// RunStatus returns a run's status: "running", "completed" or "failed".
func RunStatus(ctx context.Context, pool *pgxpool.Pool, runID int64) (string, error) {
	var status string
	err := pool.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1`, runID).Scan(&status)
	if err != nil {
		return "", fmt.Errorf("store: run %d status: %w", runID, err)
	}
	return status, nil
}

// FinishRun writes the run's final event and updates runs.status, in ONE
// transaction, so the diary (events) and the quick-lookup summary (status)
// can never disagree. status is "completed" (event RunCompleted) or
// "failed" (event RunFailed). seq is the next free event number.
func FinishRun(ctx context.Context, pool *pgxpool.Pool, runID, fence int64, seq int, status string, payload any) error {
	eventType := map[string]string{"completed": "RunCompleted", "failed": "RunFailed"}[status]
	if eventType == "" {
		return fmt.Errorf("store: finish run: bad status %q", status)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := AppendEvent(ctx, tx, runID, fence, seq, eventType, payload); err != nil {
		return err
	}
	// "AND status = 'running'": a run can only be finished once.
	tag, err := tx.Exec(ctx,
		`UPDATE runs SET status = $2 WHERE id = $1 AND status = 'running'`, runID, status)
	if err != nil {
		return fmt.Errorf("store: update status: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: run %d", ErrNotRunning, runID)
	}
	return tx.Commit(ctx)
}
