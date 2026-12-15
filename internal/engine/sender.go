package engine

import (
	"context"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DeliverFunc hands one outbox row to the outside world (e.g. an email provider).
type DeliverFunc func(ctx context.Context, row store.OutboxRow) error

// SendPending makes one pass over the outbox: claim unsent rows of this kind
// (for claimFor), deliver each, then mark it sent. Returns how many rows were
// delivered.
//
// Order matters: deliver FIRST, mark AFTER. A crash in between leaves the row
// "unsent", so it's delivered again on the next pass: at-least-once. The other
// order would lose the email forever on a crash; a duplicate beats a loss.
//
// Claiming first lets several senders run side by side (one per worker
// program): each row goes to one of them. Just READING unsent rows, two
// senders would both deliver every email before either marked it.
func SendPending(ctx context.Context, pool *pgxpool.Pool, kind string, claimFor time.Duration, deliver DeliverFunc) (int, error) {
	rows, err := store.ClaimOutbox(ctx, pool, kind, 50, claimFor)
	if err != nil {
		return 0, err
	}
	for i, row := range rows {
		if err := deliver(ctx, row); err != nil {
			return i, err // not marked: retried next pass
		}
		// 💥 a crash HERE = delivered but still "unsent" → delivered again.
		if err := store.MarkSent(ctx, pool, row.ID); err != nil {
			return i + 1, err
		}
	}
	return len(rows), nil
}

// RunSender calls SendPending every pollEvery until ctx is cancelled. Like
// RunWorker it keeps nothing in memory: the outbox table is its to-do list.
func RunSender(ctx context.Context, pool *pgxpool.Pool, kind string, deliver DeliverFunc,
	claimFor, pollEvery time.Duration, logf func(format string, args ...any)) {
	for {
		if _, err := SendPending(ctx, pool, kind, claimFor, deliver); err != nil && ctx.Err() == nil {
			logf("sender: %v (will retry)", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollEvery):
		}
	}
}
