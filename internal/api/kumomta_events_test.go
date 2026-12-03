package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestMapKumoJourneyTypes(t *testing.T) {
	tests := map[string]string{
		"Reception":        "submitted_to_mail_server",
		"Delivery":         "accepted_by_recipient_server",
		"TransientFailure": "deferred_by_recipient",
		"Delayed":          "deferred_by_recipient",
		"Bounce":           "bounced",
		"AdminBounce":      "bounced",
		"OOB":              "bounced",
		"Expiration":       "expired",
		"Feedback":         "complained",
	}
	for recordType, want := range tests {
		got, ok := mapKumoJourneyType(recordType)
		if !ok || got != want {
			t.Errorf("mapKumoJourneyType(%q) = %q, %t; want %q, true", recordType, got, ok, want)
		}
	}
	if _, ok := mapKumoJourneyType("Unknown"); ok {
		t.Fatal("unknown record type was not ignored")
	}
}

func TestDecodeKumoLogRecordsSupportsSingleAndBatchedPayloads(t *testing.T) {
	for _, raw := range []string{
		`{"type":"Delivery","id":"message-1"}`,
		`[{"type":"Delivery","id":"message-1"},{"type":"Bounce","id":"message-2"}]`,
		`{"events":[{"type":"Delivery","id":"message-1"}]}`,
	} {
		records, err := decodeKumoLogRecords([]byte(raw))
		if err != nil {
			t.Errorf("decodeKumoLogRecords(%s) error = %v", raw, err)
			continue
		}
		if len(records) == 0 {
			t.Errorf("decodeKumoLogRecords(%s) returned no records", raw)
		}
	}
}

func TestKumoCorrelationMetadataComesFromDocumentedExtraMeta(t *testing.T) {
	record := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(`{
		"meta":{"extra":{
			"campaign_id":"11111111-1111-4111-8111-111111111111",
			"recipient_id":"22222222-2222-4222-8222-222222222222",
			"delivery_job_id":"33333333-3333-4333-8333-333333333333"
		}}
	}`), &record); err != nil {
		t.Fatal(err)
	}
	metadata, err := kumoCorrelationMetadata(record)
	if err != nil {
		t.Fatalf("kumoCorrelationMetadata() error = %v", err)
	}
	if metadata["delivery_job_id"] != "33333333-3333-4333-8333-333333333333" {
		t.Fatalf("delivery_job_id = %q", metadata["delivery_job_id"])
	}
}

func TestKumoTimestampedSignatureRejectsReplayAndTampering(t *testing.T) {
	now := time.Now().UTC()
	body := []byte(`{"type":"Delivery"}`)
	sign := func(timestamp int64, payload []byte) string {
		timestampValue := strconv.FormatInt(timestamp, 10)
		mac := hmac.New(sha256.New, []byte("integration-secret"))
		_, _ = mac.Write([]byte(timestampValue + "." + string(payload)))
		return "t=" + timestampValue + ", v1=" + hex.EncodeToString(mac.Sum(nil))
	}
	valid := sign(now.Unix(), body)
	if !verifyTimestampedWebhookSignature("integration-secret", body, valid, now) {
		t.Fatal("valid signature was rejected")
	}
	if verifyTimestampedWebhookSignature("integration-secret", []byte(`{"type":"Bounce"}`), valid, now) {
		t.Fatal("tampered body was accepted")
	}
	expired := sign(now.Add(-6*time.Minute).Unix(), body)
	if verifyTimestampedWebhookSignature("integration-secret", body, expired, now) {
		t.Fatal("expired signature was accepted")
	}
}

func TestKumoWebhookSignatureMatchesDeploySmokeVector(t *testing.T) {
	const signature = "t=1700000000, v1=1f611bc4c0e0281501783aee0e79034e09e68c13275ef25e6d97d98265c063b2"
	body := []byte(`[{"type":"SendwiseDeploySmoke"}]`)
	if !verifyTimestampedWebhookSignature("integration-secret", body, signature, time.Unix(1700000000, 0)) {
		t.Fatal("known deploy smoke signature did not match the Go webhook verifier")
	}
}

func TestKumoSignedDeploySmokeBatchIsAcceptedWithoutMailOrDatabaseWrites(t *testing.T) {
	const secret = "integration-secret"
	body := []byte(`[{"type":"SendwiseDeploySmoke"}]`)
	timestamp := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(timestamp, 10) + "." + string(body)))
	signature := "t=" + strconv.FormatInt(timestamp, 10) + ", v1=" + hex.EncodeToString(mac.Sum(nil))

	request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/kumomta-events", bytes.NewReader(body))
	request.Header.Set("X-Webhook-Signature", signature)
	response := httptest.NewRecorder()
	handler := &DeliveryHandler{kumoWebhookSecret: secret}

	handler.kumoEventsWebhook(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("signed deploy smoke batch returned status %d, want %d: %s",
			response.Code, http.StatusNoContent, response.Body.String())
	}
}
