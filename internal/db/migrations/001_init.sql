-- One row per agent run (e.g. "refund agent for order 123").
CREATE TABLE runs (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    agent      TEXT        NOT NULL,                  -- which agent, e.g. 'refund'
    input      JSONB       NOT NULL,                  -- e.g. {"order_id": 123}
    status     TEXT        NOT NULL DEFAULT 'running'
               CHECK (status IN ('running', 'completed', 'failed')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Append-only history of a run: rows are only ever INSERTed, never updated
-- or deleted. Replay rebuilds a run's progress by reading these in seq order.
CREATE TABLE events (
    run_id     BIGINT      NOT NULL REFERENCES runs(id),
    seq        INT         NOT NULL,                  -- 1, 2, 3... within one run
    type       TEXT        NOT NULL,                  -- e.g. 'RunStarted', 'StepCompleted'
    payload    JSONB       NOT NULL,                  -- e.g. step name + its result
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- The database itself refuses a second "step 3" for the same run.
    PRIMARY KEY (run_id, seq)
);
