// Command engine is the entry point for the durable execution engine.
package main

import (
	"context"
	"log"
	"os"

	"github.com/Shayan047/agent-engine/internal/db"
)

func main() {
	ctx := context.Background()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = db.DefaultURL
	}

	pool, err := db.Connect(ctx, url)
	if err != nil {
		log.Fatal(err) // no database = nothing to do; stop now
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatal(err)
	}
	log.Println("agent-engine: database ready")
}
