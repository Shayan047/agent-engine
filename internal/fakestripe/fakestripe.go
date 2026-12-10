// Package fakestripe stands in for Stripe in demos and tests: a payment
// provider that REMEMBERS idempotency keys, like the real one does.
//
// Pretend this is another company's database. It sits in our Postgres only
// for convenience: it creates its own table (not in our migrations) and never
// joins our transactions, because real Stripe can't join them either.
package fakestripe

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrKeyReused means a key came back with different parameters: Stripe
// refuses that instead of guessing which request was meant.
var ErrKeyReused = errors.New("fakestripe: idempotency key reused with different parameters")

type Stripe struct{ pool *pgxpool.Pool }

// New connects the fake to its own table, creating it on first use.
func New(ctx context.Context, pool *pgxpool.Pool) (*Stripe, error) {
	// Same lock number as db.Migrate: several workers starting together on an
	// empty database must not create the table at the same moment.
	_, err := pool.Exec(ctx, `SELECT pg_advisory_xact_lock(727001);
	CREATE TABLE IF NOT EXISTS fake_stripe_refunds (
		id              BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		idempotency_key TEXT   NOT NULL UNIQUE,
		order_id        BIGINT NOT NULL,
		amount_cents    BIGINT NOT NULL,  -- money as whole cents: floats can't hold 0.10 exactly
		created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	if err != nil {
		return nil, fmt.Errorf("fakestripe: create table: %w", err)
	}
	return &Stripe{pool: pool}, nil
}

// Refund moves money once per key. A new key creates a refund ("re_7"); the
// same key again returns that SAME refund and moves nothing. Same pattern as
// our StartRun: the UNIQUE key decides inside Postgres, no check-then-insert.
func (s *Stripe) Refund(ctx context.Context, key string, orderID, amountCents int64) (string, error) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO fake_stripe_refunds (idempotency_key, order_id, amount_cents)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (idempotency_key) DO NOTHING
		 RETURNING id`,
		key, orderID, amountCents).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Key seen before: a repeat. Same parameters → hand back the first refund.
		var same bool
		err = s.pool.QueryRow(ctx,
			`SELECT id, order_id = $2 AND amount_cents = $3
			 FROM fake_stripe_refunds WHERE idempotency_key = $1`,
			key, orderID, amountCents).Scan(&id, &same)
		if err == nil && !same {
			return "", fmt.Errorf("%w: key %q", ErrKeyReused, key)
		}
	}
	if err != nil {
		return "", fmt.Errorf("fakestripe: refund: %w", err)
	}
	return fmt.Sprintf("re_%d", id), nil
}

// RefundCount is the bank statement: how many times money REALLY moved for
// an order. Tests use it to prove "exactly one refund".
func (s *Stripe) RefundCount(ctx context.Context, orderID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM fake_stripe_refunds WHERE order_id = $1`, orderID).Scan(&n)
	return n, err
}
