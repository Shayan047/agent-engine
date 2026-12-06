package db

import (
	"context"
	"os"
	"testing"
	"time"
)

// testURL lets CI or another machine point tests elsewhere via DATABASE_URL;
// locally it falls back to the docker compose database.
func testURL() string {
	if u := os.Getenv("DATABASE_URL"); u != "" {
		return u
	}
	return DefaultURL
}

func TestConnect(t *testing.T) {
	// Give up after 5s instead of hanging forever if Postgres is unreachable.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := Connect(ctx, testURL())
	if err != nil {
		t.Fatalf("Connect failed (is `docker compose up -d` running?): %v", err)
	}
	defer pool.Close()

	// One real query, to prove we can do more than ping.
	var one int
	if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("SELECT 1 failed: %v", err)
	}
	if one != 1 {
		t.Fatalf("SELECT 1 returned %d", one)
	}
}

func TestConnectFailsFast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Port 1 has nothing listening: Connect must return an error, not a pool.
	pool, err := Connect(ctx, "postgres://engine:engine@localhost:1/engine?sslmode=disable")
	if err == nil {
		pool.Close()
		t.Fatal("expected an error for an unreachable database, got nil")
	}
}
