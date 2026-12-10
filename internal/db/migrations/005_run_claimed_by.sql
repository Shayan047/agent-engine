-- Which worker has this run, e.g. 'worker-a'. NULL = free to claim. The row
-- lock taken while claiming lasts only milliseconds; this column is what
-- remembers the claim afterwards.
ALTER TABLE runs ADD COLUMN claimed_by TEXT;
