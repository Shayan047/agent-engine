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

// Migrate applies every migration file that hasn't been applied yet, in name
// order (001, 002, ...). Safe to call on every startup.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	// The record of which files already ran lives in the database it describes.
	_, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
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
		if err := applyOne(ctx, pool, name); err != nil {
			return fmt.Errorf("migrate %s: %w", name, err)
		}
	}
	return nil
}

// applyOne runs one file and records it in ONE transaction: if we crash
// halfway, neither the tables nor the "done" mark exist, so the next start
// simply tries again. Never "half a migration".
func applyOne(ctx context.Context, pool *pgxpool.Pool, name string) error {
	tx, err := pool.Begin(ctx)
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
