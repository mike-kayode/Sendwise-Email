ALTER TABLE campaigns
    ADD COLUMN IF NOT EXISTS delivery_deadline_hours integer NOT NULL DEFAULT 12,
    ADD COLUMN IF NOT EXISTS delivery_deadline_at timestamptz,
    ADD COLUMN IF NOT EXISTS deadline_cancel_attempted_at timestamptz,
    ADD COLUMN IF NOT EXISTS deadline_cancelled_at timestamptz,
    ADD CONSTRAINT campaigns_delivery_deadline_hours_check
        CHECK (delivery_deadline_hours BETWEEN 1 AND 720);

CREATE INDEX IF NOT EXISTS campaigns_delivery_deadline_idx
    ON campaigns (delivery_deadline_at)
    WHERE delivery_deadline_at IS NOT NULL
      AND deadline_cancelled_at IS NULL;
