# agent-engine

A durable execution engine for LLM agents, written in Go with Postgres as the single source of truth.
Agent runs survive crashes and resume from the last completed step; tool calls never run twice.

## Status
Setup only. Stage 1 (event log + replay) is next.

## Run locally
```sh
docker compose up -d          # start Postgres on localhost:5432 (user/pass/db: engine)
docker compose ps             # wait until STATUS shows "healthy"
go run ./cmd/engine
```

Connection string: `postgres://engine:engine@localhost:5432/engine?sslmode=disable`

## Layout
- `cmd/engine/` — the engine binary (`main` package)
- `internal/` — engine code; Go forbids other modules from importing it
- `internal/db/migrations/` — SQL files that create the database tables (embedded into the binary)
