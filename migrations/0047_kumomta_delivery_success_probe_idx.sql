CREATE INDEX IF NOT EXISTS delivery_journey_kumomta_success_probe_idx
    ON delivery_journey_events (event_timestamp DESC)
    WHERE source = 'kumomta_webhook'
      AND event_type = 'accepted_by_recipient_server'
      AND event_metadata->>'egress_source' = 'kumomta_ipv4';
