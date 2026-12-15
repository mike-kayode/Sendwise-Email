package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestKumoWebhookRecordsIdempotentJourneyTimeline(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for delivery journey integration")
	}
	ctx := context.Background()
	orgID := uuid.NewString()
	campaignID, contactID, recipientID, jobID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	email := "kumojourney-" + uuid.NewString() + "@example.test"
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO organizations (id, name, slug)
		VALUES ($1::uuid, 'Kumo journey integration', $2::text)
	`, orgID, "kumo-journey-"+orgID); err != nil {
		t.Fatalf("create organization: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO contacts (id, organization_id, email, status)
		VALUES ($1::uuid, $2::uuid, $3::text, 'subscribed')
	`, contactID, orgID, email); err != nil {
		t.Fatalf("create contact: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaigns (id, organization_id, name, subject, content, status)
		VALUES ($1::uuid, $2::uuid, 'Kumo event timeline', 'Test', '{}'::jsonb, 'sending')
	`, campaignID, orgID); err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO delivery_jobs (id, organization_id, campaign_id, contact_id, message_id, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::text, 'submitted')
	`, jobID, orgID, campaignID, contactID, "message-"+jobID+"@example.test"); err != nil {
		t.Fatalf("create delivery job: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaign_recipient_tracking
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id, tracking_id, email)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::text, $7::text)
	`, orgID, campaignID, recipientID, contactID, jobID, "trk_"+jobID, email); err != nil {
		t.Fatalf("create recipient tracking: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	correlation := map[string]string{
		"campaign_id": campaignID, "recipient_id": recipientID, "delivery_job_id": jobID,
	}
	records := []map[string]any{
		{
			"type": "Reception", "id": "kumo-message-1", "event_time": now.Add(-3 * time.Minute),
			"recipient": email, "meta": map[string]any{"extra": correlation},
		},
		{
			"type": "TransientFailure", "id": "kumo-message-1", "event_time": now.Add(-2 * time.Minute),
			"recipient": email, "num_attempts": 1, "meta": map[string]any{"extra": correlation},
			"response": map[string]any{
				"code": 451, "enhanced_code": map[string]int{"class": 4, "subject": 7, "detail": 1},
				"content": "Temporary delivery failure",
			},
			"peer_address": map[string]string{"name": "mx.example.test", "addr": "192.0.2.10"},
		},
		{
			"type": "Delivery", "id": "kumo-message-1", "event_time": now.Add(-time.Minute),
			"recipient": email, "num_attempts": 2, "meta": map[string]any{"extra": correlation},
			"response": map[string]any{
				"code": 250, "enhanced_code": map[string]int{"class": 2, "subject": 0, "detail": 0},
				"content": "Accepted",
			},
			"peer_address": map[string]string{"name": "mx.example.test", "addr": "192.0.2.10"},
		},
	}
	payload, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal Kumo records: %v", err)
	}
	timestamp := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(integrationCfg.KumoWebhookSecret))
	_, _ = fmt.Fprintf(mac, "%d.%s", timestamp, payload)
	signature := fmt.Sprintf("t=%d, v1=%s", timestamp, hex.EncodeToString(mac.Sum(nil)))

	server := newIntegrationServer(t)
	for replay := 0; replay < 2; replay++ {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/kumomta-events", strings.NewReader(string(payload)))
		request.Header.Set("X-Webhook-Signature", signature)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("webhook replay %d status = %d, body=%s", replay, response.Code, response.Body.String())
		}
		var pending int
		if err := integrationPool.QueryRow(ctx, `
			SELECT count(*) FROM kumomta_webhook_batches
			WHERE payload = $1::jsonb
		`, string(payload)).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("persisted webhook batch count = %d, err=%v; want 1 before async processing", pending, err)
		}
		var applied int
		if err := integrationPool.QueryRow(ctx, `
			SELECT count(*) FROM delivery_journey_events
			WHERE delivery_job_id = $1::uuid AND source = 'kumomta_webhook'
		`, jobID).Scan(&applied); err != nil || applied != replay*len(records) {
			t.Fatalf("webhook events applied before background processing = %d, err=%v; want %d",
				applied, err, replay*len(records))
		}
		if processed, err := server.processOneKumoWebhookBatch(ctx); err != nil || !processed {
			t.Fatalf("process persisted Kumo webhook batch = %v, err=%v", processed, err)
		}
	}

	var status string
	if err := integrationPool.QueryRow(ctx, `
		SELECT journey_status
		FROM campaign_recipient_tracking
		WHERE organization_id = $1::uuid AND delivery_job_id = $2::uuid
	`, orgID, jobID).Scan(&status); err != nil || status != "accepted_by_recipient_server" {
		t.Fatalf("journey status = %q, err=%v; want accepted_by_recipient_server", status, err)
	}
	var eventCount int
	if err := integrationPool.QueryRow(ctx, `
		SELECT count(*)
		FROM delivery_journey_events
		WHERE organization_id = $1::uuid AND delivery_job_id = $2::uuid
		  AND source = 'kumomta_webhook'
	`, orgID, jobID).Scan(&eventCount); err != nil || eventCount != 3 {
		t.Fatalf("Kumo journey events = %d, err=%v; want 3 after signed replay", eventCount, err)
	}
	var code int
	var enhanced, reason, remoteHost string
	var attempt int
	if err := integrationPool.QueryRow(ctx, `
		SELECT smtp_code, enhanced_code, reason, remote_mx_host, attempt_number
		FROM delivery_journey_events
		WHERE organization_id = $1::uuid AND delivery_job_id = $2::uuid
		  AND event_type = 'accepted_by_recipient_server'
	`, orgID, jobID).Scan(&code, &enhanced, &reason, &remoteHost, &attempt); err != nil {
		t.Fatalf("load Kumo delivery event: %v", err)
	}
	if code != 250 || enhanced != "2.0.0" || reason != "Accepted" ||
		remoteHost != "mx.example.test" || attempt != 2 {
		t.Fatalf("stored delivery details = %d %q %q %q attempt=%d", code, enhanced, reason, remoteHost, attempt)
	}
}
