-- The outbox: "please deliver this" requests written by steps, in the SAME
-- transaction as the step's StepCompleted event. Unlike `events` this is a
-- to-do list, not the diary: a sender (chunk 2.7) will deliver the rows.
CREATE TABLE outbox (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id     BIGINT      NOT NULL REFERENCES runs(id),
    kind       TEXT        NOT NULL,                  -- e.g. 'email'
    payload    JSONB       NOT NULL,                  -- e.g. {"order_id": 123, "text": "..."}
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
