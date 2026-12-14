-- A claim now has a time limit: after lease_expires_at anyone may claim the
-- run again, so a crashed worker can't keep it forever.
ALTER TABLE runs ADD COLUMN lease_expires_at TIMESTAMPTZ;
-- Claims made before leases existed have no expiry and would stay stuck: free them.
UPDATE runs SET claimed_by = NULL;
