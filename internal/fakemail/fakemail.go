// Package fakemail stands in for an email provider: another company's system
// that delivers whatever it is handed. Unlike fakestripe it does NOT remember
// ids, so a repeated send arrives twice; we keep every delivery to count them.
package fakemail

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Mailbox struct{ pool *pgxpool.Pool }

// New connects the fake to its own table, creating it on first use.
func New(ctx context.Context, pool *pgxpool.Pool) (*Mailbox, error) {
	// Same lock number as db.Migrate: several workers starting together on an
	// empty database must not create the table at the same moment.
	_, err := pool.Exec(ctx, `SELECT pg_advisory_xact_lock(727001);
	CREATE TABLE IF NOT EXISTS fake_mailbox (
		id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
		message_id  BIGINT NOT NULL,  -- our outbox row id; NOT unique: repeats are kept
		payload     JSONB  NOT NULL,
		received_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	if err != nil {
		return nil, fmt.Errorf("fakemail: create table: %w", err)
	}
	return &Mailbox{pool: pool}, nil
}

// Send delivers an email. messageID travels with it (like a Message-ID
// header): a receiver COULD drop repeats by it; this one deliberately doesn't.
func (m *Mailbox) Send(ctx context.Context, messageID int64, payload json.RawMessage) error {
	_, err := m.pool.Exec(ctx,
		`INSERT INTO fake_mailbox (message_id, payload) VALUES ($1, $2)`, messageID, payload)
	if err != nil {
		return fmt.Errorf("fakemail: send: %w", err)
	}
	return nil
}

// Deliveries counts how many times a message really arrived.
func (m *Mailbox) Deliveries(ctx context.Context, messageID int64) (int, error) {
	var n int
	err := m.pool.QueryRow(ctx,
		`SELECT count(*) FROM fake_mailbox WHERE message_id = $1`, messageID).Scan(&n)
	return n, err
}
