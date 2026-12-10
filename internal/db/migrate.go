package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The SQL files are copied into the compiled program, so the engine never
// has to find them on disk at runtime.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrateLock is the advisory lock number for "someone is migrating". The value
// means nothing to Postgres; it only works because every worker asks for the
// SAME one, so it must be a constant, never generated.
const migrateLock = 727001

// Migrate applies every migration file that hasn't been applied yet, in name
// order (001, 002, ...). Safe to call on every startup, also by several
// workers at once: one migrates, the others wait and then find nothing to do.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	// The lock belongs to one CONNECTION, so take one out of the pool and use
	// it for everything: lock, migrate, unlock.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("migrate: get connection: %w", err)
	}
	defer conn.Release()

	// Lock BEFORE checking what's done. Checking first is the race: the
	// answer "not done yet" would be out of date by the time we act on it.
	// This line waits while another worker migrates. If that worker crashes,
	// its connection closes and Postgres frees the lock by itself.
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLock); err != nil {
		return fmt.Errorf("migrate: lock: %w", err)
	}
	// Unlock even if ctx was cancelled meanwhile: otherwise the connection
	// would go back to the pool still holding the lock.
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLock)

	// The record of which files already ran lives in the database it describes.
	_, err = conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    TEXT PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`)
	if err != nil {
		return fmt.Errorf("migrate: create schema_migrations: %w", err)
	}

	names, err := fs.Glob(migrationFiles, "migrations/*.sql") // sorted by name
	if err != nil {
		return fmt.Errorf("migrate: list files: %w", err)
	}
	for _, name := range names {
		if err := applyOne(ctx, conn, name); err != nil {
			return fmt.Errorf("migrate %s: %w", name, err)
		}
	}
	return nil
}

// applyOne runs one file and records it in ONE transaction: if we crash
// halfway, neither the tables nor the "done" mark exist, so the next start
// simply tries again. Never "half a migration".
func applyOne(ctx context.Context, conn *pgxpool.Conn, name string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) // undoes everything unless Commit ran first

	var done bool
	err = tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, name).Scan(&done)
	if err != nil {
		return err
	}
	if done {
		return nil // already applied on an earlier start: skip
	}

	sql, err := migrationFiles.ReadFile(name)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, string(sql)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, name); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
