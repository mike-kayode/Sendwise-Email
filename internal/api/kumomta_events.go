package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khayode/email-platform/internal/deliveryjourney"
	"github.com/khayode/email-platform/internal/httpx"
)

const maxKumoEventsBody = 4 << 20

type kumoJourneyMatch struct {
	OrganizationID string
	JobID          string
	RecipientID    string
	Email          string
}

func (h *DeliveryHandler) kumoEventsWebhook(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxKumoEventsBody+1))
	if err != nil || len(raw) > maxKumoEventsBody {
		httpx.Error(w, http.StatusBadRequest, "invalid_body", "KumoMTA event body is too large or could not be read.")
		return
	}
	if !verifyTimestampedWebhookSignature(h.kumoWebhookSecret, raw, r.Header.Get("X-Webhook-Signature"), time.Now()) {
		httpx.Error(w, http.StatusUnauthorized, "invalid_signature", "Invalid KumoMTA event signature.")
		return
	}
	records, err := decodeKumoLogRecords(raw)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_body", "Invalid KumoMTA log-record payload.")
		return
	}
	if len(records) > 1000 {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "too_many_events", "A KumoMTA request may contain at most 1000 records.")
		return
	}
	hasEvents := false
	for _, record := range records {
		if _, ok := mapKumoJourneyType(telemetryString(record, "type")); ok {
			hasEvents = true
			break
		}
	}
	if hasEvents {
		sum := sha256.Sum256(raw)
		_, err := h.pool.Exec(r.Context(), `
			INSERT INTO kumomta_webhook_batches (payload_hash, payload)
			SELECT $1::text, $2::jsonb
			WHERE NOT EXISTS (
				SELECT 1
				FROM kumomta_webhook_batches
				WHERE payload_hash = $1::text
			)
		`, hex.EncodeToString(sum[:]), string(raw))
		if err != nil {
			h.logger.Error("persist KumoMTA webhook batch", "error", err)
			httpx.Error(w, http.StatusServiceUnavailable, "event_persistence_failed", "KumoMTA events could not be persisted; retry the signed request.")
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func verifyTimestampedWebhookSignature(secret string, body []byte, signatureHeader string, now time.Time) bool {
	if secret == "" {
		return false
	}
	signature, ok := parseWebhookSignature(signatureHeader)
	if !ok {
		return false
	}
	signedAt := time.Unix(signature.Timestamp, 0)
	if delta := now.Sub(signedAt); delta < -5*time.Minute || delta > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%d.%s", signature.Timestamp, body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(signature.HMAC), []byte(expected))
}

func decodeKumoLogRecords(raw []byte) ([]map[string]json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, errors.New("empty KumoMTA log-record payload")
	}
	if strings.HasPrefix(trimmed, "[") {
		var records []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &records); err != nil {
			return nil, fmt.Errorf("decode KumoMTA log-record batch: %w", err)
		}
		if records == nil {
			return nil, errors.New("KumoMTA log-record batch must be an array of objects")
		}
		return records, nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, fmt.Errorf("decode KumoMTA log record: %w", err)
	}
	if len(object) == 0 {
		return nil, errors.New("KumoMTA log record must be an object")
	}
	if events, ok := object["events"]; ok {
		var records []map[string]json.RawMessage
		if err := json.Unmarshal(events, &records); err != nil || records == nil {
			return nil, errors.New("KumoMTA events must be an array of log-record objects")
		}
		return records, nil
	}
	return []map[string]json.RawMessage{object}, nil
}

func applyKumoLogRecord(ctx context.Context, tx pgx.Tx, record map[string]json.RawMessage) error {
	eventType, ok := mapKumoJourneyType(telemetryString(record, "type"))
	if !ok {
		return nil
	}
	eventID := telemetryString(record, "id")
	occurredAt, ok := kumoEventTime(record)
	if eventID == "" || !ok {
		return errors.New("KumoMTA log record is missing id or event timestamp")
	}
	metadata, err := kumoCorrelationMetadata(record)
	if err != nil {
		return err
	}
	match, err := resolveKumoEventMatch(ctx, tx, metadata, kumoRecordRecipients(record))
	if err != nil {
		return err
	}
	if match == nil {
		return errors.New("KumoMTA log record metadata did not match a delivery job")
	}

	response := kumoNestedObject(record, "response")
	remoteHost := kumoNestedString(record, "peer_address", "name")
	code := kumoNestedInt(response, "code")
	enhancedCode := kumoEnhancedCode(response["enhanced_code"])
	reason := kumoNestedString(record, "response", "content")
	attempt, hasAttempt := telemetryInt(record, "num_attempts")
	if !hasAttempt {
		attempt = 0
	}
	sourceEventID := strings.Join([]string{
		eventID,
		telemetryString(record, "type"),
		occurredAt.UTC().Format(time.RFC3339Nano),
		strings.ToLower(match.Email),
	}, ":")
	rawRecord, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode KumoMTA event metadata: %w", err)
	}
	_, err = deliveryjourney.RecordTx(ctx, tx, deliveryjourney.Event{
		OrganizationID: match.OrganizationID,
		JobID:          match.JobID,
		Type:           eventType,
		Source:         "kumomta_webhook",
		SourceEventID:  sourceEventID,
		OccurredAt:     occurredAt,
		RemoteHost:     remoteHost,
		SMTPCode:       code,
		EnhancedCode:   enhancedCode,
		Reason:         reason,
		Attempt:        &attempt,
		Metadata:       rawRecord,
	})
	if err != nil {
		return fmt.Errorf("record KumoMTA delivery journey event: %w", err)
	}
	return nil
}

func mapKumoJourneyType(recordType string) (string, bool) {
	switch recordType {
	case "Reception":
		return "submitted_to_mail_server", true
	case "Delivery":
		return "accepted_by_recipient_server", true
	case "TransientFailure", "Delayed":
		return "deferred_by_recipient", true
	case "Bounce", "AdminBounce", "OOB":
		return "bounced", true
	case "Expiration":
		return "expired", true
	case "Feedback":
		return "complained", true
	default:
		return "", false
	}
}

func kumoEventTime(record map[string]json.RawMessage) (time.Time, bool) {
	if timestamp := telemetryString(record, "event_time"); timestamp != "" {
		parsed, err := time.Parse(time.RFC3339Nano, timestamp)
		if err == nil {
			return parsed.UTC(), true
		}
		return time.Time{}, false
	}
	raw := telemetryRaw(record, "timestamp")
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var numeric json.Number
	if err := json.Unmarshal(raw, &numeric); err != nil {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseInt(numeric.String(), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(seconds, 0).UTC(), true
}

func kumoCorrelationMetadata(record map[string]json.RawMessage) (map[string]string, error) {
	var metadata map[string]json.RawMessage
	if raw := telemetryRaw(record, "meta"); len(raw) > 0 {
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return nil, errors.New("KumoMTA log record metadata is not an object")
		}
	}
	extra := map[string]json.RawMessage{}
	if raw := telemetryRaw(metadata, "extra"); len(raw) > 0 {
		if err := json.Unmarshal(raw, &extra); err != nil {
			return nil, errors.New("KumoMTA extra metadata is not an object")
		}
	}
	result := make(map[string]string, 3)
	for _, key := range []string{"campaign_id", "recipient_id", "delivery_job_id"} {
		var value string
		if len(extra[key]) > 0 {
			if err := json.Unmarshal(extra[key], &value); err != nil {
				return nil, fmt.Errorf("KumoMTA correlation field %s must be a string", key)
			}
		}
		result[key] = value
	}
	if result["campaign_id"] == "" || result["recipient_id"] == "" || result["delivery_job_id"] == "" {
		return nil, errors.New("KumoMTA log record is missing Sendwise correlation metadata")
	}
	for _, key := range []string{"campaign_id", "recipient_id", "delivery_job_id"} {
		if _, err := uuid.Parse(result[key]); err != nil {
			return nil, fmt.Errorf("KumoMTA correlation field %s is invalid", key)
		}
	}
	return result, nil
}

func resolveKumoEventMatch(
	ctx context.Context,
	tx pgx.Tx,
	metadata map[string]string,
	recipients []string,
) (*kumoJourneyMatch, error) {
	recipient := ""
	if len(recipients) == 1 {
		recipient = recipients[0]
	}
	var match kumoJourneyMatch
	err := tx.QueryRow(ctx, `
		SELECT organization_id::text, delivery_job_id::text, recipient_id::text, email
		FROM campaign_recipient_tracking
		WHERE campaign_id = $1::uuid
		  AND recipient_id = $2::uuid
		  AND delivery_job_id = $3::uuid
		  AND ($4::text = '' OR lower(email) = lower($4::text))
	`, metadata["campaign_id"], metadata["recipient_id"], metadata["delivery_job_id"], recipient).
		Scan(&match.OrganizationID, &match.JobID, &match.RecipientID, &match.Email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve KumoMTA delivery metadata: %w", err)
	}
	return &match, nil
}

func kumoRecordRecipients(record map[string]json.RawMessage) []string {
	raw := telemetryRaw(record, "recipient")
	if len(raw) == 0 {
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) == nil {
		result := make([]string, 0, len(values))
		for _, value := range values {
			if address := parseMailAddress(value); address != "" {
				result = append(result, address)
			}
		}
		return result
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		if address := parseMailAddress(value); address != "" {
			return []string{address}
		}
	}
	return nil
}

func kumoNestedObject(object map[string]json.RawMessage, key string) map[string]json.RawMessage {
	var nested map[string]json.RawMessage
	_ = json.Unmarshal(telemetryRaw(object, key), &nested)
	return nested
}

func kumoNestedString(object map[string]json.RawMessage, key, field string) string {
	return telemetryString(kumoNestedObject(object, key), field)
}

func kumoNestedInt(object map[string]json.RawMessage, key string) *int {
	value, ok := telemetryInt(object, key)
	if !ok {
		return nil
	}
	return &value
}

func kumoEnhancedCode(raw json.RawMessage) string {
	var value struct {
		Class   int `json:"class"`
		Subject int `json:"subject"`
		Detail  int `json:"detail"`
	}
	if json.Unmarshal(raw, &value) == nil && value.Class > 0 {
		return fmt.Sprintf("%d.%d.%d", value.Class, value.Subject, value.Detail)
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return ""
}
