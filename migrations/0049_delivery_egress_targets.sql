CREATE TABLE IF NOT EXISTS delivery_egress_targets (
    target text PRIMARY KEY CHECK (target IN ('gmail', 'yahoo', 'outlook', 'generic')),
    status text NOT NULL CHECK (status IN ('ok', 'blocked', 'unknown')),
    checked_at timestamptz NOT NULL,
    last_ok_at timestamptz,
    last_blocked_at timestamptz,
    detail text NOT NULL DEFAULT '',
    checks jsonb NOT NULL DEFAULT '[]'::jsonb,
    consecutive_failures integer NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT now()
);
