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
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const kumoMessageIDPrefix = "kumo:"

type KumoSubmissionLedger interface {
	Reserve(ctx context.Context, jobID, payloadHash string) (bool, error)
	SetState(ctx context.Context, jobID, state string) error
}

type PostgresKumoSubmissionLedger struct {
	pool *pgxpool.Pool
}

func NewKumoSubmissionLedger(pool *pgxpool.Pool) *PostgresKumoSubmissionLedger {
	return &PostgresKumoSubmissionLedger{pool: pool}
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
	if tag.RowsAffected() == 1 {
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit KumoMTA submission reservation: %w", err)
		}
		return true, nil
	}

	var existingHash, state string
	if err := tx.QueryRow(ctx, `
		SELECT payload_hash, state
		FROM kumomta_submission_ledger
		WHERE delivery_job_id = $1::uuid
		FOR UPDATE
	`, jobID).Scan(&existingHash, &state); err != nil {
		return false, fmt.Errorf("read KumoMTA submission reservation: %w", err)
	}
	if existingHash != payloadHash {
		return false, errors.New("KumoMTA delivery job payload changed after reservation")
	}
	if state != "retryable" {
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit KumoMTA submission lookup: %w", err)
		}
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE kumomta_submission_ledger
		SET state = 'in_flight'::text, updated_at = now()
		WHERE delivery_job_id = $1::uuid
	`, jobID); err != nil {
		return false, fmt.Errorf("reacquire KumoMTA submission: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit KumoMTA submission reacquisition: %w", err)
	}
	return true, nil
}

func (l *PostgresKumoSubmissionLedger) SetState(ctx context.Context, jobID, state string) error {
	tag, err := l.pool.Exec(ctx, `
		UPDATE kumomta_submission_ledger
		SET state = $2::text, updated_at = now()
		WHERE delivery_job_id = $1::uuid
	`, jobID, state)
	if err != nil {
		return fmt.Errorf("update KumoMTA submission state: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("KumoMTA submission reservation disappeared")
	}
	return nil
}

type KumoTransport struct {
	endpoint string
	token    string
	client   *http.Client
	ledger   KumoSubmissionLedger
	slots    chan struct{}
}

func NewKumoTransport(endpoint, token string, maxConcurrency int, ledger KumoSubmissionLedger) *KumoTransport {
	if maxConcurrency < 1 {
		maxConcurrency = 1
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
		ledger: ledger,
		slots:  make(chan struct{}, maxConcurrency),
	}
}

func NewKumoTransportWithCA(endpoint, token string, maxConcurrency int, ledger KumoSubmissionLedger, caFile string) (*KumoTransport, error) {
	transport := NewKumoTransport(endpoint, token, maxConcurrency, ledger)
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
	SuccessCount int `json:"success_count"`
	FailCount    int `json:"fail_count"`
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
	reserved, err := t.ledger.Reserve(ctx, message.DeliveryJobID, hex.EncodeToString(hash[:]))
	if err != nil {
		return nil, infrastructureError(err)
	}
	if !reserved {
		return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
	}

	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-ctx.Done():
		if err := t.setState(ctx, message.DeliveryJobID, "retryable"); err != nil {
			return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
		}
		return nil, infrastructureError(ctx.Err())
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(requestBody))
	if err != nil {
		_ = t.setState(ctx, message.DeliveryJobID, "retryable")
		return nil, fmt.Errorf("create KumoMTA injection request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth("sendwise", t.token)

	var requestWritten atomic.Bool
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			requestWritten.Store(info.Err == nil)
		},
	}))
	response, err := t.client.Do(request)
	if err != nil {
		if requestWritten.Load() {
			return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
		}
		if stateErr := t.setState(ctx, message.DeliveryJobID, "retryable"); stateErr != nil {
			return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
		}
		return nil, infrastructureError(err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusTooManyRequests {
		if err := t.setState(ctx, message.DeliveryJobID, "retryable"); err != nil {
			return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
		}
		return nil, &ProviderError{
			StatusCode: response.StatusCode,
			Temporary:  true,
			Message:    "KumoMTA temporarily rejected injection",
		}
	}
	if response.StatusCode >= 500 {
		return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = t.setState(ctx, message.DeliveryJobID, "rejected")
		return nil, &TerminalError{Err: &ProviderError{
			StatusCode: response.StatusCode,
			Message:    "KumoMTA rejected injection",
		}}
	}

	var result kumoInjectResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
	}
	if result.SuccessCount != 1 || result.FailCount != 0 {
		_ = t.setState(ctx, message.DeliveryJobID, "rejected")
		return nil, &TerminalError{Err: errors.New("KumoMTA did not accept the recipient")}
	}
	if err := t.setState(ctx, message.DeliveryJobID, "accepted"); err != nil {
		return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
	}
	return &Result{MessageID: kumoMessageIDPrefix + message.DeliveryJobID, Accepted: true}, nil
}

func (t *KumoTransport) setState(ctx context.Context, jobID, state string) error {
	stateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return t.ledger.SetState(stateCtx, jobID, state)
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
