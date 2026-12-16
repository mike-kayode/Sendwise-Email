CREATE TABLE IF NOT EXISTS kumomta_daily_volume (
    sending_date date PRIMARY KEY,
    reserved integer NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    consumed integer NOT NULL DEFAULT 0 CHECK (consumed >= 0)
);

CREATE TABLE IF NOT EXISTS kumomta_daily_volume_reservations (
    delivery_job_id uuid PRIMARY KEY REFERENCES delivery_jobs(id) ON DELETE CASCADE,
    sending_date date NOT NULL,
    state text NOT NULL CHECK (state IN ('reserved', 'consumed', 'released')),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS kumomta_global_rate_state (
    id smallint PRIMARY KEY CHECK (id = 1),
    next_allowed_at timestamptz NOT NULL
);

ALTER TABLE delivery_egress_targets
    ADD COLUMN IF NOT EXISTS probe_family text NOT NULL DEFAULT 'ipv4'
    CHECK (probe_family IN ('ipv4', 'ipv6'));
