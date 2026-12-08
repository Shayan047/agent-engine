-- The caller's idempotency key: one per INTENDED action ("refund order 123"),
-- resent unchanged on every retry. UNIQUE makes Postgres the referee: two
-- requests with the same key can never both create a run, even at the same
-- instant. Old stage-1 runs get NULL, and NULLs never clash with each other.
ALTER TABLE runs ADD COLUMN idempotency_key TEXT UNIQUE;
