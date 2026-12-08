ALTER TABLE kumomta_submission_ledger
    ADD COLUMN IF NOT EXISTS recovery_scheduled_at timestamptz,
    ADD COLUMN IF NOT EXISTS recovery_due_at timestamptz;

CREATE INDEX IF NOT EXISTS kumomta_submission_ledger_recovery_due_idx
    ON kumomta_submission_ledger (recovery_due_at)
    WHERE recovery_due_at IS NOT NULL;
