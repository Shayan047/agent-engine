-- When the sender delivered the row. NULL = still to send. The outbox is a
-- to-do list (not the append-only diary), so updating this column is fine.
ALTER TABLE outbox ADD COLUMN sent_at TIMESTAMPTZ;
