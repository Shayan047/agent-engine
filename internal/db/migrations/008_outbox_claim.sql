-- A sender claims outbox rows before delivering them, like a worker claims a
-- run: until claimed_until, other senders leave the row alone. A crashed
-- sender's claim simply expires and the row is picked up again.
-- NULL = never claimed.
ALTER TABLE outbox ADD COLUMN claimed_until TIMESTAMPTZ;
