package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Shayan047/agent-engine/internal/store"
)

// Enqueue is a step for side effects the outside world can't deduplicate
// (email has no idempotency key). Instead of DOING the side effect, it writes
// "please deliver this" into the outbox, in ONE transaction with the step's
// StepCompleted event. Both rows live in our Postgres, so this transaction
// really is all-or-nothing:
//
//	crash before COMMIT → neither exists → replay enqueues again → 1 row
//	crash after COMMIT  → both exist     → replay skips the step  → 1 row
//	stale worker        → its event hits ErrConflict or ErrFenced → rollback takes its row too
//
// Returns the outbox row id (saved as the step's result). Delivery: chunk 2.7.
func Enqueue(ctx context.Context, r *Run, name, kind string, payload any) (int64, error) {
	i := r.cursor
	r.cursor++
	if i < len(r.saved) {
		return replay[int64](r, i, name) // already enqueued: no second row
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("engine: enqueue %q: begin: %w", name, err)
	}
	defer tx.Rollback(ctx) // any error below → the outbox row vanishes too

	id, err := store.EnqueueOutbox(ctx, tx, r.ID, kind, payload)
	if err != nil {
		return 0, err
	}
	data, err := json.Marshal(id)
	if err != nil {
		return 0, err
	}
	seq := r.lastSeq + 1
	// Rides on the same tx: if seq is taken (ErrConflict), we return, the
	// deferred Rollback runs, and the outbox row above is never committed.
	if err := store.AppendEvent(ctx, tx, r.ID, r.fence, seq, "StepCompleted",
		stepPayload{Name: name, Result: data}); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("engine: enqueue %q: commit: %w", name, err)
	}
	r.lastSeq = seq
	return id, nil
}
