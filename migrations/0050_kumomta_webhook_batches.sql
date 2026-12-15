CREATE TABLE IF NOT EXISTS kumomta_webhook_batches (
    id bigserial PRIMARY KEY,
    payload_hash text NOT NULL,
    payload jsonb NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error text
);

CREATE INDEX IF NOT EXISTS kumomta_webhook_batches_pending_idx
    ON kumomta_webhook_batches (next_attempt_at, id);

CREATE INDEX IF NOT EXISTS kumomta_webhook_batches_hash_idx
    ON kumomta_webhook_batches (payload_hash);
