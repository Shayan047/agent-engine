// Package db opens the engine's connection to Postgres, the single source of truth.
package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultURL points at the Postgres started by docker-compose.yml.
const DefaultURL = "postgres://engine:engine@localhost:5432/engine?sslmode=disable"

// Connect opens a connection pool and proves the database is reachable.
//
// pgxpool.New only parses the URL and sets things up; it does not talk to
// Postgres yet. Without the Ping below, a down database would go unnoticed
// until the first real query, deep inside a run (e.g. right after the LLM
// approved the refund), far away from the real cause.
func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("db: bad config: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close() // don't leak the pool if we're not going to return it
		return nil, fmt.Errorf("db: cannot reach postgres: %w", err)
	}
	return pool, nil
}
