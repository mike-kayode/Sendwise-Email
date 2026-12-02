ALTER TABLE sending_domains
    ADD COLUMN IF NOT EXISTS dkim_previous_keys jsonb NOT NULL DEFAULT '[]'::jsonb;
