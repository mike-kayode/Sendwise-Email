CREATE TABLE IF NOT EXISTS kumomta_submission_ledger (
    delivery_job_id uuid PRIMARY KEY REFERENCES delivery_jobs(id) ON DELETE CASCADE,
    payload_hash text NOT NULL,
    state text NOT NULL CHECK (state IN ('in_flight', 'retryable', 'accepted', 'rejected')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS kumomta_submission_ledger_state_updated_idx
    ON kumomta_submission_ledger (state, updated_at);
