ALTER TABLE delivery_journey_events
    DROP CONSTRAINT IF EXISTS delivery_journey_events_source_check;

ALTER TABLE delivery_journey_events
    ADD CONSTRAINT delivery_journey_events_source_check
    CHECK (source IN (
        'sendwise', 'stalwart', 'stalwart_webhook', 'kumomta_webhook',
        'dsn', 'reconciliation', 'backfill', 'tracking'
    )) NOT VALID;

ALTER TABLE delivery_journey_events
    VALIDATE CONSTRAINT delivery_journey_events_source_check;
