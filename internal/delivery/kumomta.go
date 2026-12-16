package delivery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"
)

const kumoMessageIDPrefix = "kumo:"

const (
	maxKumoResponseBytes      = 1 << 20
	maxKumoResponseLogBytes   = 500
	maxKumoFailureReasonRunes = 300
)

var (
	kumoSensitiveFieldPattern = regexp.MustCompile(`(?i)(["']?(?:authorization|password|token|secret|api[_-]?key|private[_-]?key|credential)["']?\s*:\s*["']?)[^"'\s,}]+`)
	kumoAuthValuePattern      = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/-]+=*`)
)

type KumoSubmissionLedger interface {
	Reserve(ctx context.Context, jobID, payloadHash string) (bool, error)
	State(ctx context.Context, jobID string) (string, error)
}

func reacquireKumoSubmission(existingHash, payloadHash, state string) (bool, error) {
	if state == "retryable" {
		return true, nil
	}
	if existingHash != payloadHash {
		return false, errors.New("KumoMTA delivery job payload changed after reservation")
	}
	return false, nil
}

type PostgresKumoSubmissionLedger struct {
	pool                 *pgxpool.Pool
	dailyCap             int
	globalMessagesPerMin int
}

type DailyVolumeLimitError struct {
	RetryAfter time.Duration
}

func (e *DailyVolumeLimitError) Error() string {
	return "KumoMTA daily volume cap reached"
}

func NewKumoSubmissionLedger(pool *pgxpool.Pool, dailyCap ...int) *PostgresKumoSubmissionLedger {
	cap := 200
	if len(dailyCap) > 0 && dailyCap[0] > 0 {
		cap = dailyCap[0]
	}
	return NewKumoSubmissionLedgerWithLimits(pool, cap, 5)
}

type KumoGlobalRateLimitError struct {
	RetryAfter time.Duration
}

func (e *KumoGlobalRateLimitError) Error() string {
	return "KumoMTA global messages-per-minute limit reached"
}

func NewKumoSubmissionLedgerWithLimits(pool *pgxpool.Pool, dailyCap, globalMessagesPerMinute int) *PostgresKumoSubmissionLedger {
	return &PostgresKumoSubmissionLedger{
		pool:                 pool,
		dailyCap:             dailyCap,
		globalMessagesPerMin: globalMessagesPerMinute,
	}
}

func (l *PostgresKumoSubmissionLedger) Reserve(ctx context.Context, jobID, payloadHash string) (bool, error) {
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin KumoMTA submission reservation: %w", err)
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		INSERT INTO kumomta_submission_ledger (delivery_job_id, payload_hash, state)
		VALUES ($1::uuid, $2::text, 'in_flight'::text)
		ON CONFLICT (delivery_job_id) DO NOTHING
	`, jobID, payloadHash)
	if err != nil {
		return false, fmt.Errorf("insert KumoMTA submission reservation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var existingHash, state string
		if err := tx.QueryRow(ctx, `
			SELECT payload_hash, state
			FROM kumomta_submission_ledger
			WHERE delivery_job_id = $1::uuid
			FOR UPDATE
		`, jobID).Scan(&existingHash, &state); err != nil {
			return false, fmt.Errorf("read KumoMTA submission reservation: %w", err)
		}
		reacquire, err := reacquireKumoSubmission(existingHash, payloadHash, state)
		if err != nil {
			return false, err
		}
		if !reacquire {
			if err := tx.Commit(ctx); err != nil {
				return false, fmt.Errorf("commit KumoMTA submission lookup: %w", err)
			}
			return false, nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE kumomta_submission_ledger
			SET payload_hash = $2::text, state = 'in_flight'::text, updated_at = now()
			WHERE delivery_job_id = $1::uuid
		`, jobID, payloadHash); err != nil {
			return false, fmt.Errorf("reacquire KumoMTA submission: %w", err)
		}
	}

	if err := l.reserveDailyVolume(ctx, tx, jobID); err != nil {
		return false, err
	}
	if err := l.reserveGlobalRate(ctx, tx); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit KumoMTA submission reservation: %w", err)
	}
	return true, nil
}

func (l *PostgresKumoSubmissionLedger) reserveGlobalRate(ctx context.Context, tx pgx.Tx) error {
	if l.globalMessagesPerMin < 1 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO kumomta_global_rate_state (id, next_allowed_at)
		VALUES (1::smallint, now())
		ON CONFLICT (id) DO NOTHING
	`); err != nil {
		return fmt.Errorf("initialize KumoMTA global rate state: %w", err)
	}
	var waitSeconds float64
	if err := tx.QueryRow(ctx, `
		SELECT GREATEST(0, EXTRACT(EPOCH FROM next_allowed_at - now()))
		FROM kumomta_global_rate_state
		WHERE id = 1::smallint
		FOR UPDATE
	`).Scan(&waitSeconds); err != nil {
		return fmt.Errorf("read KumoMTA global rate state: %w", err)
	}
	if wait := time.Duration(waitSeconds * float64(time.Second)); wait > 0 {
		return &KumoGlobalRateLimitError{RetryAfter: wait}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE kumomta_global_rate_state
		SET next_allowed_at = now() + ($1::double precision * interval '1 second')
		WHERE id = 1::smallint
	`, 60.0/float64(l.globalMessagesPerMin)); err != nil {
		return fmt.Errorf("reserve KumoMTA global message-rate slot: %w", err)
	}
	return nil
}

func (l *PostgresKumoSubmissionLedger) reserveDailyVolume(ctx context.Context, tx pgx.Tx, jobID string) error {
	if l.dailyCap < 1 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO kumomta_daily_volume (sending_date)
		VALUES ((now() AT TIME ZONE 'UTC')::date)
		ON CONFLICT (sending_date) DO NOTHING
	`); err != nil {
		return fmt.Errorf("initialize KumoMTA daily volume: %w", err)
	}
	var reservationState string
	err := tx.QueryRow(ctx, `
		SELECT state
		FROM kumomta_daily_volume_reservations
		WHERE delivery_job_id = $1::uuid
		FOR UPDATE
	`, jobID).Scan(&reservationState)
	if err == nil && reservationState == "reserved" {
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read KumoMTA daily reservation: %w", err)
	}
	reservationExists := err == nil
	var sendingDate time.Time
	err = tx.QueryRow(ctx, `
		UPDATE kumomta_daily_volume
		SET reserved = reserved + 1
		WHERE sending_date = (now() AT TIME ZONE 'UTC')::date
		  AND reserved + consumed < $1::integer
		RETURNING sending_date::timestamptz
	`, l.dailyCap).Scan(&sendingDate)
	if errors.Is(err, pgx.ErrNoRows) {
		var retryAfterSeconds float64
		if err := tx.QueryRow(ctx, `
			SELECT GREATEST(
				1,
				EXTRACT(EPOCH FROM (
					((now() AT TIME ZONE 'UTC')::date + 1)::timestamp - (now() AT TIME ZONE 'UTC')
				))
			)
		`).Scan(&retryAfterSeconds); err != nil {
			return fmt.Errorf("calculate KumoMTA daily volume reset: %w", err)
		}
		retryAfter := time.Duration(retryAfterSeconds * float64(time.Second))
		return &DailyVolumeLimitError{RetryAfter: retryAfter}
	}
	if err != nil {
		return fmt.Errorf("reserve KumoMTA daily volume: %w", err)
	}
	if reservationExists {
		_, err = tx.Exec(ctx, `
			UPDATE kumomta_daily_volume_reservations
			SET sending_date = (now() AT TIME ZONE 'UTC')::date, state = 'reserved', updated_at = now()
			WHERE delivery_job_id = $1::uuid
		`, jobID)
	} else {
		_, err = tx.Exec(ctx, `
			INSERT INTO kumomta_daily_volume_reservations (delivery_job_id, sending_date, state)
			VALUES ($1::uuid, (now() AT TIME ZONE 'UTC')::date, 'reserved')
		`, jobID)
	}
	if err != nil {
		return fmt.Errorf("persist KumoMTA daily reservation: %w", err)
	}
	return nil
}

func ConsumeKumoDailyReservation(ctx context.Context, tx pgx.Tx, jobID string) error {
	// Ambiguous injection outcomes consume capacity conservatively.
	_, err := tx.Exec(ctx, `
		INSERT INTO kumomta_daily_volume (sending_date)
		VALUES ((now() AT TIME ZONE 'UTC')::date)
		ON CONFLICT (sending_date) DO NOTHING;
	`)
	if err != nil {
		return fmt.Errorf("initialize accepted KumoMTA daily volume: %w", err)
	}
	_, err = tx.Exec(ctx, `
		WITH changed AS (
			UPDATE kumomta_daily_volume_reservations
			SET state = 'consumed', updated_at = now()
			WHERE delivery_job_id = $1::uuid AND state = 'reserved'
			RETURNING sending_date
		), inserted AS (
			INSERT INTO kumomta_daily_volume_reservations (delivery_job_id, sending_date, state)
			SELECT $1::uuid, (now() AT TIME ZONE 'UTC')::date, 'consumed'
			WHERE NOT EXISTS (SELECT 1 FROM changed)
			ON CONFLICT (delivery_job_id) DO NOTHING
			RETURNING sending_date
		), adjustments AS (
			SELECT sending_date, -1 AS reserved_delta, 1 AS consumed_delta FROM changed
			UNION ALL
			SELECT sending_date, 0 AS reserved_delta, 1 AS consumed_delta FROM inserted
		), totals AS (
			SELECT sending_date, sum(reserved_delta)::integer AS reserved_delta,
			       sum(consumed_delta)::integer AS consumed_delta
			FROM adjustments
			GROUP BY sending_date
		)
		UPDATE kumomta_daily_volume volume
		SET reserved = GREATEST(0, volume.reserved + totals.reserved_delta),
		    consumed = volume.consumed + totals.consumed_delta
		FROM totals
		WHERE volume.sending_date = totals.sending_date
	`, jobID)
	if err != nil {
		return fmt.Errorf("consume KumoMTA daily volume reservation: %w", err)
	}
	return nil
}

func ReleaseKumoDailyReservation(ctx context.Context, tx pgx.Tx, jobID string) error {
	_, err := tx.Exec(ctx, `
		WITH changed AS (
			UPDATE kumomta_daily_volume_reservations
			SET state = 'released', updated_at = now()
			WHERE delivery_job_id = $1::uuid AND state = 'reserved'
			RETURNING sending_date
		)
		UPDATE kumomta_daily_volume volume
		SET reserved = GREATEST(0, volume.reserved - 1)
		FROM changed
		WHERE volume.sending_date = changed.sending_date
	`, jobID)
	if err != nil {
		return fmt.Errorf("release KumoMTA daily volume reservation: %w", err)
	}
	return nil
}

func (l *PostgresKumoSubmissionLedger) State(ctx context.Context, jobID string) (string, error) {
	var state string
	if err := l.pool.QueryRow(ctx, `
		SELECT state FROM kumomta_submission_ledger
		WHERE delivery_job_id = $1::uuid
	`, jobID).Scan(&state); err != nil {
		return "", fmt.Errorf("read KumoMTA submission state: %w", err)
	}
	return state, nil
}

type KumoTransport struct {
	endpoint string
	token    string
	client   *http.Client
	ledger   KumoSubmissionLedger
	slots    chan struct{}
	injector *rate.Limiter
	logger   *slog.Logger
}

func NewKumoTransport(endpoint, token string, maxConcurrency int, ledger KumoSubmissionLedger) *KumoTransport {
	return NewKumoTransportWithRate(endpoint, token, maxConcurrency, 3, ledger)
}

func NewKumoTransportWithLogger(endpoint, token string, maxConcurrency int, ledger KumoSubmissionLedger, logger *slog.Logger) *KumoTransport {
	return NewKumoTransportWithRateAndLogger(endpoint, token, maxConcurrency, 3, ledger, logger)
}

func NewKumoTransportWithRate(
	endpoint, token string,
	maxConcurrency, injectRate int,
	ledger KumoSubmissionLedger,
) *KumoTransport {
	return NewKumoTransportWithRateAndLogger(endpoint, token, maxConcurrency, injectRate, ledger, nil)
}

func NewKumoTransportWithRateAndLogger(
	endpoint, token string,
	maxConcurrency, injectRate int,
	ledger KumoSubmissionLedger,
	logger *slog.Logger,
) *KumoTransport {
	return NewKumoTransportWithGlobalCap(endpoint, token, maxConcurrency, injectRate, 0, ledger, logger)
}

func NewKumoTransportWithGlobalCap(
	endpoint, token string,
	maxConcurrency, injectRate, globalMessagesPerMinute int,
	ledger KumoSubmissionLedger,
	logger *slog.Logger,
) *KumoTransport {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	if injectRate < 1 {
		injectRate = 3
	}
	if logger == nil {
		logger = slog.Default()
	}
	effectiveRate := rate.Limit(injectRate)
	if globalMessagesPerMinute > 0 {
		globalRate := rate.Limit(float64(globalMessagesPerMinute) / 60)
		if globalRate < effectiveRate {
			effectiveRate = globalRate
		}
	}
	return &KumoTransport{
		endpoint: endpoint,
		token:    token,
		client: &http.Client{
			Timeout: 45 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		ledger:   ledger,
		slots:    make(chan struct{}, maxConcurrency),
		injector: rate.NewLimiter(effectiveRate, 1),
		logger:   logger,
	}
}

func NewKumoTransportWithCA(endpoint, token string, maxConcurrency int, ledger KumoSubmissionLedger, caFile string) (*KumoTransport, error) {
	return NewKumoTransportWithCAAndLogger(endpoint, token, maxConcurrency, ledger, caFile, nil)
}

func NewKumoTransportWithCAAndLogger(endpoint, token string, maxConcurrency int, ledger KumoSubmissionLedger, caFile string, logger *slog.Logger) (*KumoTransport, error) {
	return NewKumoTransportWithCAAndLoggerAndRate(endpoint, token, maxConcurrency, 3, ledger, caFile, logger)
}

func NewKumoTransportWithCAAndLoggerAndRate(
	endpoint, token string,
	maxConcurrency, injectRate int,
	ledger KumoSubmissionLedger,
	caFile string,
	logger *slog.Logger,
) (*KumoTransport, error) {
	return NewKumoTransportWithCAAndLoggerAndGlobalCap(
		endpoint, token, maxConcurrency, injectRate, 0, ledger, caFile, logger,
	)
}

func NewKumoTransportWithCAAndLoggerAndGlobalCap(
	endpoint, token string,
	maxConcurrency, injectRate, globalMessagesPerMinute int,
	ledger KumoSubmissionLedger,
	caFile string,
	logger *slog.Logger,
) (*KumoTransport, error) {
	transport := NewKumoTransportWithGlobalCap(
		endpoint, token, maxConcurrency, injectRate, globalMessagesPerMinute, ledger, logger,
	)
	if strings.TrimSpace(caFile) == "" {
		return transport, nil
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read KumoMTA injection CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("KumoMTA injection CA file contains no valid certificates")
	}
	transport.client.Transport = &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
		},
		MaxIdleConnsPerHost: maxConcurrency,
	}
	return transport, nil
}

type kumoInjectRequest struct {
	EnvelopeSender  string                `json:"envelope_sender"`
	Content         string                `json:"content"`
	Recipients      []kumoInjectRecipient `json:"recipients"`
	TemplateDialect string                `json:"template_dialect"`
}

type kumoInjectRecipient struct {
	Email    string            `json:"email"`
	Metadata map[string]string `json:"metadata"`
}

type kumoInjectResponse struct {
	SuccessCount     int             `json:"success_count"`
	FailCount        int             `json:"fail_count"`
	FailedRecipients json.RawMessage `json:"failed_recipients"`
	Errors           json.RawMessage `json:"errors"`
}

type kumoAdminBounceRequest struct {
	Campaign        string `json:"campaign"`
	Duration        string `json:"duration"`
	Reason          string `json:"reason"`
	SuppressLogging bool   `json:"suppress_logging"`
}

func (t *KumoTransport) CancelCampaign(ctx context.Context, campaignID string) error {
	if strings.TrimSpace(campaignID) == "" {
		return errors.New("KumoMTA campaign cancellation requires a campaign ID")
	}
	if !strings.HasSuffix(t.endpoint, "/api/inject/v1") {
		return errors.New("KumoMTA injection URL does not support campaign cancellation")
	}
	payload, err := json.Marshal(kumoAdminBounceRequest{
		Campaign:        campaignID,
		Duration:        "72h",
		Reason:          "Sendwise campaign delivery deadline reached",
		SuppressLogging: true,
	})
	if err != nil {
		return fmt.Errorf("encode KumoMTA campaign cancellation: %w", err)
	}
	endpoint := strings.TrimSuffix(t.endpoint, "/api/inject/v1") + "/api/admin/bounce/v1"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create KumoMTA campaign cancellation request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth("sendwise", t.token)
	response, err := t.client.Do(request)
	if err != nil {
		return fmt.Errorf("request KumoMTA campaign cancellation: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("KumoMTA campaign cancellation returned HTTP %d", response.StatusCode)
	}
	return nil
}

func (t *KumoTransport) Send(ctx context.Context, message Message) (*Result, error) {
	if t.ledger == nil {
		return nil, errors.New("KumoMTA submission ledger is not configured")
	}
	if message.CampaignID == "" || message.RecipientID == "" || message.DeliveryJobID == "" {
		return nil, &TerminalError{Err: errors.New("KumoMTA delivery metadata is incomplete")}
	}

	envelopeSender := message.EnvelopeFrom
	if envelopeSender == "" {
		envelopeSender = message.From
	}
	message.DKIM = nil
	content, err := marshalMessage(message)
	if err != nil {
		return nil, fmt.Errorf("prepare KumoMTA message: %w", err)
	}
	content = stripMessageHeader(content, "To")
	requestBody, err := json.Marshal(kumoInjectRequest{
		EnvelopeSender: envelopeSender,
		Content:        string(content),
		Recipients: []kumoInjectRecipient{{
			Email: message.To,
			Metadata: map[string]string{
				"campaign_id":     message.CampaignID,
				"recipient_id":    message.RecipientID,
				"delivery_job_id": message.DeliveryJobID,
			},
		}},
		TemplateDialect: "Static",
	})
	if err != nil {
		return nil, fmt.Errorf("encode KumoMTA injection request: %w", err)
	}

	hashInput, err := json.Marshal(struct {
		ID            string            `json:"id"`
		WorkspaceID   string            `json:"workspace_id"`
		CampaignID    string            `json:"campaign_id"`
		RecipientID   string            `json:"recipient_id"`
		DeliveryJobID string            `json:"delivery_job_id"`
		From          string            `json:"from"`
		EnvelopeFrom  string            `json:"envelope_from"`
		To            string            `json:"to"`
		Subject       string            `json:"subject"`
		HTML          string            `json:"html"`
		Text          string            `json:"text"`
		Headers       map[string]string `json:"headers"`
		Attachments   []Attachment      `json:"attachments"`
	}{
		ID:            message.ID,
		WorkspaceID:   message.WorkspaceID,
		CampaignID:    message.CampaignID,
		RecipientID:   message.RecipientID,
		DeliveryJobID: message.DeliveryJobID,
		From:          message.From,
		EnvelopeFrom:  envelopeSender,
		To:            message.To,
		Subject:       message.Subject,
		HTML:          message.HTML,
		Text:          message.Text,
		Headers:       message.Headers,
		Attachments:   message.Attachments,
	})
	if err != nil {
		return nil, fmt.Errorf("hash KumoMTA injection: %w", err)
	}
	hash := sha256.Sum256(hashInput)
	if err := t.injector.Wait(ctx); err != nil {
		return nil, infrastructureError(err)
	}
	reserved, err := t.ledger.Reserve(ctx, message.DeliveryJobID, hex.EncodeToString(hash[:]))
	if err != nil {
		var capErr *DailyVolumeLimitError
		if errors.As(err, &capErr) {
			return nil, capErr
		}
		var rateErr *KumoGlobalRateLimitError
		if errors.As(err, &rateErr) {
			return nil, rateErr
		}
		return nil, infrastructureError(err)
	}
	if !reserved {
		state, err := t.ledger.State(ctx, message.DeliveryJobID)
		if err != nil {
			return nil, infrastructureError(err)
		}
		if state == "accepted" {
			return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
		}
		return nil, &ProviderError{
			Temporary: true,
			Message:   "KumoMTA submission is already in flight and has not been confirmed",
		}
	}

	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-ctx.Done():
		return nil, infrastructureError(ctx.Err())
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(requestBody))
	if err != nil {
		return nil, infrastructureError(fmt.Errorf("create KumoMTA injection request: %w", err))
	}
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth("sendwise", t.token)

	response, err := t.client.Do(request)
	if err != nil {
		return nil, infrastructureError(err)
	}
	defer response.Body.Close()

	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, maxKumoResponseBytes))

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		t.logRejectedInjection(message.DeliveryJobID, response.StatusCode, responseBody)
		return nil, &ProviderError{
			StatusCode: response.StatusCode,
			Temporary:  true,
			Message:    "KumoMTA rejected injection",
		}
	}

	if readErr != nil {
		return nil, &ProviderError{
			Temporary: true,
			Message:   "could not read KumoMTA injection response",
		}
	}
	var result kumoInjectResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return nil, &ProviderError{
			Temporary: true,
			Message:   "could not decode KumoMTA injection response",
		}
	}
	if result.SuccessCount != 1 || result.FailCount != 0 {
		t.logRejectedInjection(message.DeliveryJobID, response.StatusCode, responseBody)
		reason := failureReason(result, t.token)
		if reason == "" {
			reason = "KumoMTA did not accept the recipient"
		} else {
			reason = "KumoMTA did not accept the recipient: " + reason
		}
		return nil, &ProviderError{
			StatusCode: response.StatusCode,
			Temporary:  true,
			Message:    reason,
		}
	}
	return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
}

func (t *KumoTransport) logRejectedInjection(jobID string, status int, body []byte) {
	if len(body) > maxKumoResponseLogBytes {
		body = body[:maxKumoResponseLogBytes]
	}
	body = []byte(t.sanitizeResponseText(string(body)))
	if len(body) > maxKumoResponseLogBytes {
		body = body[:maxKumoResponseLogBytes]
	}
	t.logger.Error("KumoMTA rejected injection",
		"job_id", jobID,
		"http_status", status,
		"response_body", string(body),
	)
}

func failureReason(result kumoInjectResponse, token string) string {
	var details []string
	collectFailureDetails(result.FailedRecipients, true, &details)
	collectFailureDetails(result.Errors, true, &details)

	seen := make(map[string]struct{}, len(details))
	reasons := make([]string, 0, len(details))
	for _, detail := range details {
		detail = strings.TrimSpace(sanitizeKumoResponseText(detail, token))
		if detail == "" {
			continue
		}
		if _, exists := seen[detail]; exists {
			continue
		}
		seen[detail] = struct{}{}
		reasons = append(reasons, detail)
	}
	return truncateRunes(strings.Join(reasons, "; "), maxKumoFailureReasonRunes)
}

func collectFailureDetails(raw json.RawMessage, includeStrings bool, details *[]string) {
	if len(raw) == 0 {
		return
	}
	var value any
	if json.Unmarshal(raw, &value) == nil {
		collectKumoFailureDetails(value, includeStrings, details)
	}
}

func collectKumoFailureDetails(value any, includeString bool, details *[]string) {
	switch typed := value.(type) {
	case string:
		if includeString {
			*details = append(*details, typed)
		}
	case []any:
		for _, item := range typed {
			collectKumoFailureDetails(item, includeString, details)
		}
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			switch strings.ToLower(key) {
			case "error", "errors", "message", "reason", "detail", "description", "error_message", "error_detail", "failure_reason":
				collectKumoFailureDetails(typed[key], true, details)
			case "email", "recipient", "address", "id":
				continue
			default:
				collectKumoFailureDetails(typed[key], strings.Contains(key, "@"), details)
			}
		}
	}
}

func (t *KumoTransport) sanitizeResponseText(value string) string {
	return sanitizeKumoResponseText(value, t.token)
}

func sanitizeKumoResponseText(value, token string) string {
	if token != "" {
		value = strings.ReplaceAll(value, token, "[REDACTED]")
	}
	value = kumoSensitiveFieldPattern.ReplaceAllString(value, `${1}[REDACTED]`)
	return kumoAuthValuePattern.ReplaceAllString(value, "[REDACTED]")
}

func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

func stripMessageHeader(raw []byte, name string) []byte {
	headerEnd := bytes.Index(raw, []byte("\r\n\r\n"))
	if headerEnd < 0 {
		return raw
	}
	lines := strings.Split(string(raw[:headerEnd]), "\r\n")
	filtered := make([]string, 0, len(lines))
	skipContinuation := false
	for _, line := range lines {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if !skipContinuation {
				filtered = append(filtered, line)
			}
			continue
		}
		colon := strings.IndexByte(line, ':')
		skipContinuation = colon > 0 && strings.EqualFold(line[:colon], name)
		if !skipContinuation {
			filtered = append(filtered, line)
		}
	}
	return []byte(strings.Join(filtered, "\r\n") + string(raw[headerEnd:]))
}

var _ KumoSubmissionLedger = (*PostgresKumoSubmissionLedger)(nil)
var _ Provider = (*KumoTransport)(nil)
