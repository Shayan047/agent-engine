-- Fencing token: every claim adds 1, and the claiming worker keeps the new
-- number. Saves to the diary must show the CURRENT number, so a worker whose
-- run was taken over (it holds an older number) can't write any more.
-- 0 = never claimed (a fresh run, or one driven by hand in tests).
ALTER TABLE runs ADD COLUMN fence BIGINT NOT NULL DEFAULT 0;
