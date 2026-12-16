package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memoryKumoLedger struct {
	mu     sync.Mutex
	hashes map[string]string
	states map[string]string
}

func newMemoryKumoLedger() *memoryKumoLedger {
	return &memoryKumoLedger{hashes: make(map[string]string), states: make(map[string]string)}
}

func (l *memoryKumoLedger) Reserve(_ context.Context, jobID, hash string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if priorHash, ok := l.hashes[jobID]; ok {
		if l.states[jobID] == "retryable" {
			l.hashes[jobID] = hash
			l.states[jobID] = "in_flight"
			return true, nil
		}
		if priorHash != hash {
			return false, errors.New("payload changed")
		}
		return false, nil
	}
	l.hashes[jobID] = hash
	l.states[jobID] = "in_flight"
	return true, nil
}

func (l *memoryKumoLedger) SetState(_ context.Context, jobID, state string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.states[jobID]; !ok {
		return errors.New("reservation not found")
	}
	l.states[jobID] = state
	return nil
}

func (l *memoryKumoLedger) State(_ context.Context, jobID string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	state, ok := l.states[jobID]
	if !ok {
		return "", errors.New("reservation not found")
	}
	return state, nil
}

func TestKumoRetryableReservationAcceptsRefreshedPayloadOnly(t *testing.T) {
	tests := []struct {
		name        string
		existing    string
		requested   string
		state       string
		wantAcquire bool
		wantErr     bool
	}{
		{name: "retryable may refresh payload", existing: "old", requested: "new", state: "retryable", wantAcquire: true},
		{name: "in-flight payload is immutable", existing: "old", requested: "new", state: "in_flight", wantErr: true},
		{name: "same in-flight payload remains reserved", existing: "same", requested: "same", state: "in_flight"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			acquire, err := reacquireKumoSubmission(test.existing, test.requested, test.state)
			if (err != nil) != test.wantErr || acquire != test.wantAcquire {
				t.Fatalf("reacquireKumoSubmission() = (%t, %v), want (%t, error=%t)",
					acquire, err, test.wantAcquire, test.wantErr)
			}
		})
	}
}

func TestKumoTransportInjectsPerRecipientEnvelopeAndMetadata(t *testing.T) {
	const secret = "test-injection-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/inject/v1" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		username, password, ok := r.BasicAuth()
		if !ok || username != "sendwise" || password != secret {
			t.Errorf("unexpected Basic authentication")
		}
		var payload struct {
			EnvelopeSender string `json:"envelope_sender"`
			Content        string `json:"content"`
			Recipients     []struct {
				Email    string            `json:"email"`
				Metadata map[string]string `json:"metadata"`
			} `json:"recipients"`
			TemplateDialect string `json:"template_dialect"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode injection request: %v", err)
			return
		}
		if payload.EnvelopeSender != "bounces+token@bounces.example.test" {
			t.Errorf("envelope sender = %q", payload.EnvelopeSender)
		}
		if len(payload.Recipients) != 1 || payload.Recipients[0].Email != "one@example.test" {
			t.Errorf("recipients = %+v", payload.Recipients)
		}
		wantMetadata := map[string]string{
			"campaign_id": "campaign-1", "recipient_id": "recipient-1", "delivery_job_id": "job-1",
		}
		if len(payload.Recipients) == 1 && !mapsEqual(payload.Recipients[0].Metadata, wantMetadata) {
			t.Errorf("metadata = %+v, want %+v", payload.Recipients[0].Metadata, wantMetadata)
		}
		if payload.TemplateDialect != "Static" || strings.Contains(payload.Content, "\r\nTo:") {
			t.Errorf("KumoMTA content retained To header or omitted Static dialect")
		}
		if !strings.Contains(payload.Content, "List-Unsubscribe: <https://example.test/unsubscribe>") {
			t.Errorf("unsubscribe header missing from content")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0,"failed_recipients":[],"errors":[]}`)
	}))
	defer server.Close()

	transport := NewKumoTransport(server.URL+"/api/inject/v1", secret, 2, newMemoryKumoLedger())
	result, err := transport.Send(context.Background(), Message{
		ID:            "message-1",
		CampaignID:    "campaign-1",
		RecipientID:   "recipient-1",
		DeliveryJobID: "job-1",
		From:          "News <news@example.test>",
		EnvelopeFrom:  "bounces+token@bounces.example.test",
		To:            "one@example.test",
		Subject:       "Hello",
		HTML:          "<p>Body</p>",
		Text:          "Body",
		Headers: map[string]string{
			"List-Unsubscribe": "<https://example.test/unsubscribe>",
		},
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if result == nil || !result.Accepted || result.MessageID != "kumo:job-1" {
		t.Fatalf("Send() result = %+v", result)
	}
}

func TestKumoTransportGlobalMessagesPerMinuteCapsInjectorRate(t *testing.T) {
	transport := NewKumoTransportWithGlobalCap(
		"", "", 2, 3, 5, newMemoryKumoLedger(), slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if got, want := float64(transport.injector.Limit()), float64(5)/60; got != want {
		t.Fatalf("global injector rate = %v; want %v messages/second", got, want)
	}
}

func TestKumoTransportEnforcesConfiguredInjectionRate(t *testing.T) {
	requestTimes := make(chan time.Time, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestTimes <- time.Now()
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	defer server.Close()

	transport := NewKumoTransportWithRate(server.URL+"/api/inject/v1", "secret", 2, 10, newMemoryKumoLedger())
	for index := range 2 {
		message := validKumoMessage()
		message.DeliveryJobID = fmt.Sprintf("job-%d", index)
		if _, err := transport.Send(context.Background(), message); err != nil {
			t.Fatalf("Send() request %d: %v", index, err)
		}
	}
	first, second := <-requestTimes, <-requestTimes
	if interval := second.Sub(first); interval < 80*time.Millisecond {
		t.Fatalf("injection interval = %s, want at least 80ms for configured 10/s rate", interval)
	}
}

func TestKumoTransportIncludesFailureDetailsAndLogsSanitizedResponse(t *testing.T) {
	const secret = "kumomta-injection-secret"
	const requestMarker = "never-log-this-request-body"
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	responseBody := fmt.Sprintf(
		`{"success_count":0,"fail_count":1,"failed_recipients":[{"email":"one@example.test","error":"DKIM key missing; token=%s"}],"errors":[]}`,
		secret,
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responseBody)
	}))
	defer server.Close()

	ledger := newMemoryKumoLedger()
	transport := NewKumoTransportWithLogger(server.URL+"/api/inject/v1", secret, 1, ledger, logger)
	message := validKumoMessage()
	message.Text = requestMarker
	_, err := transport.Send(context.Background(), message)
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || !providerErr.Temporary {
		t.Fatalf("Send() error = %T %v, want temporary provider error", err, err)
	}
	if !strings.Contains(err.Error(), "DKIM key missing") {
		t.Fatalf("Send() error = %v, want response failure detail", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("error exposed the injection token")
	}
	if ledger.states[message.DeliveryJobID] != "in_flight" {
		t.Fatalf("transport changed ledger to %q; failure transition belongs in worker transaction",
			ledger.states[message.DeliveryJobID])
	}
	logOutput := logs.String()
	if !strings.Contains(logOutput, `"http_status":200`) ||
		!strings.Contains(logOutput, `"response_body":`) ||
		!strings.Contains(logOutput, "DKIM key missing") {
		t.Fatalf("rejection log missing HTTP status or response body: %s", logOutput)
	}
	if strings.Contains(logOutput, secret) || strings.Contains(logOutput, requestMarker) {
		t.Fatal("rejection log exposed the injection token or request body")
	}
}

func TestKumoTransportTruncatesFailureReasonTo300Characters(t *testing.T) {
	longReason := strings.Repeat("x", 400)
	responseBody := fmt.Sprintf(
		`{"success_count":0,"fail_count":1,"errors":[{"message":%q}]}`,
		longReason,
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, responseBody)
	}))
	defer server.Close()

	transport := NewKumoTransportWithLogger(server.URL+"/api/inject/v1", "secret", 1, newMemoryKumoLedger(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	_, err := transport.Send(context.Background(), validKumoMessage())
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || !providerErr.Temporary {
		t.Fatalf("Send() error = %T %v, want temporary provider error", err, err)
	}
	prefix := "provider returned HTTP 200: KumoMTA did not accept the recipient: "
	reason := strings.TrimPrefix(err.Error(), prefix)
	if len([]rune(reason)) != maxKumoFailureReasonRunes {
		t.Fatalf("failure detail length = %d runes, want %d", len([]rune(reason)), maxKumoFailureReasonRunes)
	}
}

func TestKumoTransportDoesNotConfirmMalformedOrUnsuccessful2xx(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed body", body: `{"success_count":1`},
		{name: "no successful recipient", body: `{"success_count":0,"fail_count":0}`},
		{name: "reported recipient failure", body: `{"success_count":1,"fail_count":1}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 1, newMemoryKumoLedger())

			result, err := transport.Send(context.Background(), validKumoMessage())
			var providerErr *ProviderError
			if result != nil || !errors.As(err, &providerErr) || !providerErr.Temporary {
				t.Fatalf("Send() = (%+v, %v), want a temporary failure", result, err)
			}
		})
	}
}

func TestKumoRejectedInjectionLogContainsOnlyFirst500ResponseBytes(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	transport := NewKumoTransportWithLogger("", "", 1, nil, logger)
	responseBody := strings.Repeat("x", maxKumoResponseLogBytes+200)

	transport.logRejectedInjection("job-1", http.StatusBadRequest, []byte(responseBody))

	var logRecord struct {
		Status       int    `json:"http_status"`
		ResponseBody string `json:"response_body"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &logRecord); err != nil {
		t.Fatalf("decode rejection log: %v", err)
	}
	if logRecord.Status != http.StatusBadRequest {
		t.Fatalf("logged status = %d, want %d", logRecord.Status, http.StatusBadRequest)
	}
	if len(logRecord.ResponseBody) != maxKumoResponseLogBytes || logRecord.ResponseBody != responseBody[:maxKumoResponseLogBytes] {
		t.Fatalf("logged response body = %d bytes, want first %d bytes", len(logRecord.ResponseBody), maxKumoResponseLogBytes)
	}
}

func TestKumoTransportUsesConfiguredInjectionCA(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	defer server.Close()

	caFile := t.TempDir() + "/ca.pem"
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, certificate, 0600); err != nil {
		t.Fatalf("write test CA file: %v", err)
	}
	transport, err := NewKumoTransportWithCA(server.URL+"/api/inject/v1", "secret", 1, newMemoryKumoLedger(), caFile)
	if err != nil {
		t.Fatalf("configure transport CA: %v", err)
	}
	result, err := transport.Send(context.Background(), validKumoMessage())
	if err != nil {
		t.Fatalf("Send() with configured CA: %v", err)
	}
	if result == nil || !result.Accepted {
		t.Fatalf("Send() result = %+v, want accepted", result)
	}
}

func TestKumoTransportRetriesAmbiguousJobAfterLedgerRelease(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			http.Error(w, "uncertain", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	defer server.Close()

	ledger := newMemoryKumoLedger()
	transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 1, ledger)
	message := validKumoMessage()
	first, err := transport.Send(context.Background(), message)
	if err == nil || first != nil {
		t.Fatalf("first Send() = (%+v, %v), want retryable failure", first, err)
	}
	if ledger.states[message.DeliveryJobID] != "in_flight" {
		t.Fatalf("ledger state = %q, want in_flight until worker retry transaction", ledger.states[message.DeliveryJobID])
	}
	if err := ledger.SetState(context.Background(), message.DeliveryJobID, "retryable"); err != nil {
		t.Fatalf("simulate worker retry transaction: %v", err)
	}
	second, err := transport.Send(context.Background(), message)
	if err != nil || second == nil || !second.Accepted {
		t.Fatalf("retry Send() = (%+v, %v)", second, err)
	}
	if requests != 2 {
		t.Fatalf("HTTP requests = %d, want 2", requests)
	}
}

func TestKumoTransportDoesNotTreatInFlightReservationAsAccepted(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		http.Error(w, "uncertain", http.StatusInternalServerError)
	}))
	defer server.Close()

	ledger := newMemoryKumoLedger()
	transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 1, ledger)
	message := validKumoMessage()
	if _, err := transport.Send(context.Background(), message); err == nil {
		t.Fatal("first Send() should be retryable")
	}
	if err := ledger.SetState(context.Background(), message.DeliveryJobID, "in_flight"); err != nil {
		t.Fatalf("restore ambiguous in-flight reservation: %v", err)
	}

	result, err := transport.Send(context.Background(), message)
	var providerErr *ProviderError
	if result != nil || !errors.As(err, &providerErr) || !providerErr.Temporary {
		t.Fatalf("Send() = (%+v, %v), want an unconfirmed in-flight retry error", result, err)
	}
	if requests != 1 {
		t.Fatalf("HTTP requests = %d, want no second injection", requests)
	}
	if ledger.states[message.DeliveryJobID] != "in_flight" {
		t.Fatalf("ledger state = %q, want in_flight", ledger.states[message.DeliveryJobID])
	}
}

func TestKumoTransportRetriesExplicitRateLimitOnlyAfterLedgerRelease(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			http.Error(w, "busy", http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	defer server.Close()
	ledger := newMemoryKumoLedger()
	transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 1, ledger)

	if _, err := transport.Send(context.Background(), validKumoMessage()); err == nil {
		t.Fatal("expected 429 to be retryable")
	} else {
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || !providerErr.Temporary {
			t.Fatalf("429 error = %T %v, want temporary ProviderError", err, err)
		}
	}
	if err := ledger.SetState(context.Background(), "job-1", "retryable"); err != nil {
		t.Fatalf("simulate worker retry transaction: %v", err)
	}
	if _, err := transport.Send(context.Background(), validKumoMessage()); err != nil {
		t.Fatalf("retry Send() error = %v", err)
	}
	if requests != 2 {
		t.Fatalf("HTTP requests = %d, want 2", requests)
	}
}

func TestKumoTransportAllowsFreshPayloadAfterExplicitRetryableReset(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			_, _ = io.WriteString(w, `{"success_count":0,"fail_count":1,"errors":[{"message":"headers not configured"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	defer server.Close()

	ledger := newMemoryKumoLedger()
	transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 1, ledger)
	message := validKumoMessage()
	if _, err := transport.Send(context.Background(), message); err == nil {
		t.Fatal("first Send() should be retryable")
	} else {
		var providerErr *ProviderError
		if !errors.As(err, &providerErr) || !providerErr.Temporary {
			t.Fatalf("first Send() error = %v, want temporary rejection", err)
		}
	}
	if err := ledger.SetState(context.Background(), message.DeliveryJobID, "retryable"); err != nil {
		t.Fatalf("reset ledger for safe retry: %v", err)
	}

	message.Text = "refreshed unsubscribe message"
	if _, err := transport.Send(context.Background(), message); err != nil {
		t.Fatalf("retry Send() with refreshed payload: %v", err)
	}
	if requests != 2 {
		t.Fatalf("HTTP requests = %d, want one initial rejection and one retry", requests)
	}
}

func TestKumoTransportRetriesClientRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invalid", http.StatusBadRequest)
	}))
	defer server.Close()
	transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 1, newMemoryKumoLedger())

	_, err := transport.Send(context.Background(), validKumoMessage())
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || !providerErr.Temporary {
		t.Fatalf("Send() error = %T %v, want temporary provider error", err, err)
	}
}

func TestKumoTransportBoundsConcurrentInjection(t *testing.T) {
	var active, maxActive atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		current := active.Add(1)
		for {
			previous := maxActive.Load()
			if current <= previous || maxActive.CompareAndSwap(previous, current) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	defer server.Close()
	transport := NewKumoTransport(server.URL+"/api/inject/v1", "secret", 2, newMemoryKumoLedger())

	var wait sync.WaitGroup
	for index := range 8 {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			message := validKumoMessage()
			message.DeliveryJobID = fmt.Sprintf("job-%d", index)
			if _, err := transport.Send(context.Background(), message); err != nil {
				t.Errorf("Send(%d) error = %v", index, err)
			}
		}(index)
	}
	wait.Wait()
	if got := maxActive.Load(); got > 2 {
		t.Fatalf("maximum concurrent requests = %d, want at most 2", got)
	}
}

func validKumoMessage() Message {
	return Message{
		ID:            "message-1",
		CampaignID:    "campaign-1",
		RecipientID:   "recipient-1",
		DeliveryJobID: "job-1",
		From:          "news@example.test",
		EnvelopeFrom:  "bounces+token@bounces.example.test",
		To:            "one@example.test",
		Subject:       "Hello",
		Text:          "Body",
	}
}

func mapsEqual(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range right {
		if left[key] != value {
			return false
		}
	}
	return true
}
