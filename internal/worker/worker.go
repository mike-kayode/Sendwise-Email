package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khayode/email-platform/internal/auth"
	"github.com/khayode/email-platform/internal/campaigns"
	"github.com/khayode/email-platform/internal/config"
	"github.com/khayode/email-platform/internal/delivery"
	"github.com/khayode/email-platform/internal/deliveryjourney"
	"github.com/khayode/email-platform/internal/domainwarmup"
	"github.com/khayode/email-platform/internal/messaging"
	"github.com/khayode/email-platform/internal/observability"
	"github.com/khayode/email-platform/internal/quota"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/time/rate"
)

const kumoRetryMaxAttempts = 24

type Worker struct {
	cfg       config.Config
	pool      *pgxpool.Pool
	bus       *messaging.Bus
	transport delivery.Transport
	renderer  *delivery.Renderer
	tokens    *auth.Manager
	campaigns *campaigns.Service
	logger    *slog.Logger
	limiter   *rate.Limiter

	domainMu          sync.Mutex
	domainInFlight    map[string]int
	recipientRates    map[string]*rate.Limiter
	reaperLogMu       sync.Mutex
	lastKumoReaperLog time.Time
	smtpBreaker       smtpCircuitBreaker
	journeyReconciler *deliveryjourney.Reconciler
}

func (w *Worker) releaseProcessingLease(ctx context.Context, jobID string) error {
	_, err := w.pool.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'queued', processing_started_at = NULL,
		    nats_published_at = now(), updated_at = now()
		WHERE id = $1 AND status = 'processing'
	`, jobID)
	if err != nil {
		return fmt.Errorf("release delivery job processing lease: %w", err)
	}
	return nil
}

func (w *Worker) closeSMTPBreaker() {
	if w.smtpBreaker.ProbeSucceeded(time.Now()) {
		observability.SMTPBreakerOpen.Set(0)
		w.logger.Info("SMTP circuit breaker closed; probe succeeded")
	}
}

func (w *Worker) claimForProcessing(ctx context.Context, row *jobRow) bool {
	tag, err := w.pool.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'processing', processing_started_at = now(),
		    nats_publish_claimed_at = NULL, updated_at = now()
		WHERE id = $1 AND status IN ('queued', 'deferred')
		  AND next_attempt_at <= now()
		  AND processing_started_at IS NULL
	`, row.ID)
	if err != nil {
		w.logger.Error("claim delivery job for processing", "job_id", row.ID, "error", err)
		return false
	}
	return tag.RowsAffected() == 1
}

func (w *Worker) processingHeartbeat(ctx context.Context, jobID string) {
	interval := w.cfg.NATSStalePublishTimeout / 3
	if interval <= 0 || interval > 30*time.Second {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := w.pool.Exec(ctx, `
				UPDATE delivery_jobs
				SET processing_started_at = now(), updated_at = now()
				WHERE id = $1 AND status = 'processing'
			`, jobID); err != nil && ctx.Err() == nil {
				w.logger.Warn("refresh delivery processing lease", "job_id", jobID, "error", err)
			}
		}
	}
}

func (w *Worker) deferWithoutAge(ctx context.Context, row *jobRow, delay time.Duration, reason string) error {
	if delay < time.Second {
		delay = time.Second
	}
	_, err := w.pool.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'deferred', next_attempt_at = now() + $2::interval,
		    failure_started_at = CASE
		        WHEN $4::boolean THEN failure_started_at
		        ELSE NULL
		    END,
		    processing_started_at = NULL,
		    nats_publish_claimed_at = NULL, nats_published_at = NULL,
		    last_error = $3, updated_at = now()
		WHERE id = $1 AND status = 'processing'
	`, row.ID, fmt.Sprintf("%f seconds", delay.Seconds()), reason,
		w.cfg.CampaignTransport == "kumomta")
	if err != nil {
		return fmt.Errorf("defer delivery job without age limit: %w", err)
	}
	row.Status = "deferred"
	w.recordJourneyEvent(ctx, row, "deferred_by_sendwise", "sendwise", reason, nil, nil, nil)
	return nil
}

func (w *Worker) deferInfrastructureFailure(ctx context.Context, row *jobRow, sendErr error, until time.Time) error {
	if until.Before(time.Now()) {
		until = time.Now().Add(30 * time.Second)
	}
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin SMTP infrastructure deferral: %w", err)
	}
	defer tx.Rollback(ctx)
	if w.cfg.CampaignTransport == "kumomta" {
		if _, err := tx.Exec(ctx, `
			UPDATE kumomta_submission_ledger
			SET state = 'retryable', updated_at = now()
			WHERE delivery_job_id = $1::uuid AND state = 'in_flight'
		`, row.ID); err != nil {
			return fmt.Errorf("release KumoMTA submission after infrastructure failure: %w", err)
		}
		if err := delivery.ConsumeKumoDailyReservation(ctx, tx, row.ID); err != nil {
			return err
		}
	}
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return fmt.Errorf("release campaign quota after SMTP infrastructure failure: %w", err)
	}
	_, err = tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'deferred', next_attempt_at = $2,
		    failure_started_at = CASE
		        WHEN $4::boolean THEN COALESCE(failure_started_at, now())
		        ELSE NULL
		    END,
		    processing_started_at = NULL,
		    nats_publish_claimed_at = NULL, nats_published_at = NULL,
		    last_error = $3, updated_at = now()
		WHERE id = $1 AND status = 'processing'
	`, row.ID, until, truncateError(sendErr), w.cfg.CampaignTransport == "kumomta")
	if err != nil {
		return fmt.Errorf("defer delivery after SMTP infrastructure failure: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit SMTP infrastructure deferral: %w", err)
	}
	row.Status = "deferred"
	w.recordJourneyEvent(ctx, row, "deferred_by_sendwise", "sendwise", truncateError(sendErr), nil, nil, &until)
	return nil
}

func (w *Worker) recordJourneyEvent(
	ctx context.Context,
	row *jobRow,
	stage, source, reason string,
	smtpCode, attempt *int,
	nextRetryAt *time.Time,
) {
	metadata, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		w.logger.Warn("encode delivery journey event", "job_id", row.ID, "error", err)
		return
	}
	now := time.Now().UTC()
	_, err = deliveryjourney.NewStore(w.pool).Record(ctx, deliveryjourney.Event{
		OrganizationID: row.OrganizationID,
		JobID:          row.ID,
		Type:           stage,
		Source:         source,
		SourceEventID:  fmt.Sprintf("%s:%s:%d", row.ID, stage, now.UnixNano()),
		OccurredAt:     now,
		SMTPCode:       smtpCode,
		Reason:         reason,
		Attempt:        attempt,
		NextRetryAt:    nextRetryAt,
		Metadata:       metadata,
	})
	if err != nil {
		w.logger.Warn("record delivery journey event", "job_id", row.ID, "stage", stage, "error", err)
	}
}

func (w *Worker) recordJourneyEventTx(ctx context.Context, tx pgx.Tx, event deliveryjourney.Event) error {
	if _, err := deliveryjourney.RecordTx(ctx, tx, event); err != nil {
		if errors.Is(err, deliveryjourney.ErrMissingRecipientTracking) {
			w.logger.Warn("skip delivery journey event without recipient tracking row",
				"job_id", event.JobID, "stage", event.Type)
			return nil
		}
		return err
	}
	return nil
}

var errWorkspaceSuspended = errors.New("workspace is suspended")

type jobRow struct {
	ID                  string
	OrganizationID      string
	CampaignID          string
	RecipientID         string
	ContactID           string
	MessageID           string
	Status              string
	Attempts            int
	MaxAttempts         int
	Email               string
	FirstName           string
	LastName            string
	ContactStatus       string
	CustomFields        []byte
	Subject             string
	PreviewText         string
	SenderName          string
	SenderEmail         string
	ReplyTo             string
	Content             []byte
	CampaignStatus      string
	CampaignDeadlineAt  pgtype.Timestamptz
	TrackOpens          bool
	TrackClicks         bool
	Organization        string
	SenderPostalAddress string
	SenderCompany       string
	SenderStreet        string
	SenderCity          string
	SenderRegion        string
	SenderPostalCode    string
	SenderCountry       string
	SenderWebsite       string
	SenderSupportEmail  string
	SenderFooterText    string
	SenderSocialLinks   []byte
	WarmupReservedOn    *time.Time
	QuotaReservationID  string
	QuotaDeferred       bool
	CreatedAt           time.Time
	FailureStartedAt    pgtype.Timestamptz
	TrackingID          string
}

func New(
	cfg config.Config,
	pool *pgxpool.Pool,
	bus *messaging.Bus,
	transport delivery.Transport,
	tokens *auth.Manager,
	campaignService *campaigns.Service,
	logger *slog.Logger,
) *Worker {
	if cfg.WarmupStartPerDay < 1 {
		cfg.WarmupStartPerDay = 50
	}
	if cfg.WarmupGrowthFactor < 1 {
		cfg.WarmupGrowthFactor = 1.5
	}
	if cfg.MaxDailyEmails < 1 {
		cfg.MaxDailyEmails = 10000
	}
	if cfg.NATSStalePublishTimeout <= 0 {
		cfg.NATSStalePublishTimeout = 10 * time.Minute
	}
	if cfg.DeliveryJourneyReconcileInterval <= 0 {
		cfg.DeliveryJourneyReconcileInterval = time.Minute
	}
	if cfg.DeliveryJourneyStuckAfter <= 0 {
		cfg.DeliveryJourneyStuckAfter = 30 * time.Minute
	}
	if cfg.KumoInflightTimeout <= 0 {
		cfg.KumoInflightTimeout = 30 * time.Minute
	}
	if cfg.CampaignDeliveryDeadline <= 0 {
		cfg.CampaignDeliveryDeadline = 12 * time.Hour
	}
	if cfg.KumoRetryMaxAge <= 0 {
		cfg.KumoRetryMaxAge = 72 * time.Hour
	}
	if cfg.DeliveryJourneyReconcileBatch < 1 || cfg.DeliveryJourneyReconcileBatch > 1000 {
		cfg.DeliveryJourneyReconcileBatch = 100
	}
	if cfg.PlatformMaxDomainRate < 1 {
		cfg.PlatformMaxDomainRate = 1000
	}
	if cfg.RecipientDomainDefault < 1 {
		cfg.RecipientDomainDefault = cfg.SendingRate
		if cfg.RecipientDomainDefault < 1 {
			cfg.RecipientDomainDefault = 10
		}
	}
	burst := cfg.SendingRate / 4
	if burst < 1 {
		burst = 1
	}
	worker := &Worker{
		cfg:            cfg,
		pool:           pool,
		bus:            bus,
		transport:      transport,
		renderer:       delivery.NewRenderer(),
		tokens:         tokens,
		campaigns:      campaignService,
		logger:         logger,
		limiter:        rate.NewLimiter(rate.Limit(cfg.SendingRate), burst),
		domainInFlight: make(map[string]int),
		recipientRates: make(map[string]*rate.Limiter),
	}
	if cfg.StalwartAdminUsername != "" && cfg.StalwartAdminPassword != "" {
		worker.journeyReconciler = deliveryjourney.NewReconciler(
			pool, cfg.StalwartManagementURL, cfg.StalwartAdminUsername,
			cfg.StalwartAdminPassword, cfg.BounceDomain,
			deliveryjourney.WithLogger(logger),
			deliveryjourney.WithLegacyBounceDomains(cfg.DeliveryJourneyLegacyBounceDomains...),
		)
	}
	return worker
}

func (w *Worker) Run(ctx context.Context) error {
	if _, err := w.bus.EnsureStream(ctx, "DELIVERY", []string{messaging.SubjectDeliveryJobs}); err != nil {
		return err
	}
	w.warnIfDiskSpaceLow()

	if n, err := w.campaigns.RepublishPendingWithStaleTimeout(ctx, 500, w.cfg.NATSStalePublishTimeout); err != nil {
		w.logger.Warn("republish pending jobs", "error", err)
	} else if n > 0 {
		w.logger.Info("republished pending delivery jobs", "count", n)
	}

	consumeCtx, err := w.bus.Consume(ctx, "DELIVERY", "delivery-workers", w.handleMessage)
	if err != nil {
		return err
	}
	defer consumeCtx.Stop()

	go w.schedulerLoop(ctx)
	go w.contactImportLoop(ctx)

	w.logger.Info("delivery worker started",
		"sending_rate_per_second", w.cfg.SendingRate,
		"transport", fmt.Sprintf("%T", w.transport),
	)

	<-ctx.Done()
	return nil
}

func (w *Worker) handleMessage(ctx context.Context, msg jetstream.Msg) {
	var job campaigns.JobPayload
	if err := json.Unmarshal(msg.Data(), &job); err != nil {
		w.logger.Error("decode delivery job", "error", err)
		_ = msg.Term()
		return
	}

	retryAfter, err := w.process(ctx, job)
	if err != nil || retryAfter > 0 {
		if releaseErr := w.releaseProcessingLease(ctx, job.JobID); releaseErr != nil {
			w.logger.Error("release delivery processing lease", "job_id", job.JobID, "error", releaseErr)
		}
	}
	if err != nil {
		w.logger.Error("process delivery job", "job_id", job.JobID, "error", err)
		if retryAfter <= 0 {
			retryAfter = 30 * time.Second
		}
	}
	if retryAfter > 0 {
		if err := msg.NakWithDelay(retryAfter); err != nil {
			w.logger.Warn("nack delivery job", "job_id", job.JobID, "error", err)
		}
		return
	}
	if err := msg.Ack(); err != nil {
		w.logger.Warn("ack delivery job", "job_id", job.JobID, "error", err)
	}
}

func (w *Worker) process(ctx context.Context, job campaigns.JobPayload) (time.Duration, error) {
	row, err := w.loadJob(ctx, job.JobID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return 0, nil
		}
		return 0, err
	}

	if isTerminalJobStatus(row.Status) {
		return 0, nil
	}

	if row.Status == "processing" || !w.claimForProcessing(ctx, row) {
		return 0, nil
	}
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go w.processingHeartbeat(heartbeatCtx, row.ID)
	row.Status = "processing"
	w.recordJourneyEvent(ctx, row, "picked_up", "sendwise", "Worker picked up message for delivery", nil, nil, nil)
	w.recordJourneyEvent(ctx, row, "processing", "sendwise", "", nil, nil, nil)

	if row.CampaignStatus == "cancelled" || row.CampaignStatus == "failed" {
		return 0, w.cancelPendingJob(ctx, row, "campaign_"+row.CampaignStatus)
	}
	if row.CampaignDeadlineAt.Valid && !time.Now().Before(row.CampaignDeadlineAt.Time) {
		if _, err := w.expireCampaignDeadlines(ctx, row.CampaignID); err != nil {
			return time.Minute, err
		}
		return 0, nil
	}
	if row.CampaignStatus == "paused" {
		return 0, w.deferWithoutAge(ctx, row, time.Minute, "campaign paused")
	}

	if row.ContactStatus != "subscribed" {
		return 0, w.cancelPendingJob(ctx, row, "contact_"+row.ContactStatus)
	}

	var suppressed bool
	if err := w.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM suppressions
			WHERE organization_id = $1 AND lower(email) = lower($2)
		)
	`, row.OrganizationID, row.Email).Scan(&suppressed); err != nil {
		return 0, fmt.Errorf("check suppression: %w", err)
	}
	if suppressed {
		return 0, w.cancelPendingJob(ctx, row, "suppressed")
	}

	maxMessageAge := w.cfg.MaxMessageAge
	if w.cfg.CampaignTransport == "kumomta" {
		maxMessageAge = w.cfg.KumoRetryMaxAge
	}
	if row.FailureStartedAt.Valid && maxMessageAge > 0 &&
		time.Since(row.FailureStartedAt.Time) > maxMessageAge {
		if err := w.releaseWarmupReservation(ctx, row); err != nil {
			return 30 * time.Second, err
		}
		reason := "message_expired"
		if w.cfg.CampaignTransport == "kumomta" {
			reason = "kumomta_retry_age_exceeded"
		}
		return 0, w.deadLetterJob(ctx, row, reason, fmt.Errorf("message exceeded retry age %s", maxMessageAge))
	}
	if w.cfg.CampaignTransport == "kumomta" && row.Attempts >= kumoRetryMaxAttempts {
		if err := w.releaseWarmupReservation(ctx, row); err != nil {
			return 30 * time.Second, err
		}
		return 0, w.deadLetterJob(ctx, row, "kumomta_retry_attempts_exceeded",
			fmt.Errorf("message exceeded %d KumoMTA retry attempts", kumoRetryMaxAttempts))
	}

	var ownerConflict bool
	if err := w.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sending_domains
			WHERE organization_id = $1 AND lower(domain) = lower($2) AND owner_conflict
		)
	`, row.OrganizationID, domainOf(row.SenderEmail)).Scan(&ownerConflict); err != nil {
		return 0, fmt.Errorf("check sending-domain ownership: %w", err)
	}
	if ownerConflict {
		return 0, w.failJob(ctx, row, fmt.Errorf("sending domain %q is already owned by another workspace", domainOf(row.SenderEmail)))
	}
	var domainDisabled bool
	if err := w.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sending_domains
			WHERE organization_id = $1 AND lower(domain) = lower($2)
			  AND admin_disabled_at IS NOT NULL
		)
	`, row.OrganizationID, domainOf(row.SenderEmail)).Scan(&domainDisabled); err != nil {
		return 0, fmt.Errorf("check platform sending-domain disable: %w", err)
	}
	if domainDisabled {
		return 0, w.failJob(ctx, row, fmt.Errorf("sending domain %q has been disabled by a platform administrator", domainOf(row.SenderEmail)))
	}

	var authorizedSender bool
	if err := w.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM campaigns cp
			JOIN sender_identities si
			  ON si.id = cp.sender_identity_id AND si.organization_id = cp.organization_id
			JOIN sending_domains sd
			  ON sd.organization_id = si.organization_id AND lower(sd.domain) = lower(si.domain)
			WHERE cp.id = $1 AND cp.organization_id = $2
			  AND lower(si.local_part || '@' || si.domain) = lower(cp.sender_email)
			  AND sd.status = 'verified' AND NOT sd.owner_conflict
			  AND sd.admin_disabled_at IS NULL
		)
	`, row.CampaignID, row.OrganizationID).Scan(&authorizedSender); err != nil {
		return 0, fmt.Errorf("check campaign sender identity: %w", err)
	}
	if !authorizedSender {
		return 0, w.failJob(ctx, row, errors.New("campaign From address is not a verified sender identity owned by this workspace"))
	}
	if !completeSenderProfile(row) {
		return 0, w.failJob(ctx, row, errors.New("complete the sender profile before sending campaigns"))
	}

	if w.cfg.RequireVerifiedDomain {
		senderDomain := domainOf(row.SenderEmail)
		var verified bool
		if err := w.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM sending_domains
				WHERE organization_id = $1 AND lower(domain) = lower($2)
				  AND status = 'verified' AND admin_disabled_at IS NULL
			)
		`, row.OrganizationID, senderDomain).Scan(&verified); err != nil {
			return 0, fmt.Errorf("check sending domain: %w", err)
		}
		if !verified {
			return 0, w.failJob(ctx, row, fmt.Errorf("sending domain %q is not verified", senderDomain))
		}
	}

	// Workspace suspension and abuse pauses remain independent of domain quotas.
	if err := w.checkTenantQuota(ctx, row.OrganizationID); err != nil {
		if errors.Is(err, errWorkspaceSuspended) {
			return 0, w.deferWithoutAge(ctx, row, time.Minute, "workspace sending suspended")
		}
		return 0, w.failJob(ctx, row, err)
	}

	deferred, err := w.reserveWarmupSlot(ctx, row)
	if err != nil {
		return 30 * time.Second, err
	}
	if deferred {
		w.recordJourneyEvent(ctx, row, "deferred_by_sendwise", "sendwise",
			"sending domain warm-up daily cap reached", nil, nil, nil)
		return 0, nil
	}

	if err := w.limiter.Wait(ctx); err != nil {
		return 30 * time.Second, err
	}
	recipientDomain := domainOf(row.Email)
	if err := w.recipientLimiter(recipientDomain).Wait(ctx); err != nil {
		return 30 * time.Second, err
	}
	if row.TrackOpens || row.TrackClicks {
		trackingID, err := w.ensureRecipientTracking(ctx, row)
		if err != nil {
			w.logger.Warn("recipient tracking unavailable; rendering untracked email",
				"job_id", row.ID, "error", err)
			row.TrackOpens = false
			row.TrackClicks = false
		} else {
			row.TrackingID = trackingID
		}
	}

	unsubscribeToken, err := w.tokens.IssueUnsubscribe(row.OrganizationID, row.ContactID)
	if err != nil {
		return 30 * time.Second, fmt.Errorf("issue unsubscribe token: %w", err)
	}
	unsubscribeURL := strings.TrimRight(w.cfg.APIBaseURL, "/") + "/api/v1/public/unsubscribe?token=" + url.QueryEscape(unsubscribeToken)

	data := personalizationData(row, unsubscribeURL)
	data["app_base_url"] = w.cfg.AppBaseURL
	data["sender_company"] = row.SenderCompany
	data["sender_postal_address"] = senderPostalAddress(row)
	data["sender_website"] = row.SenderWebsite
	data["sender_support_email"] = row.SenderSupportEmail
	data["sender_footer_text"] = row.SenderFooterText
	data["sender_social_links"] = string(row.SenderSocialLinks)
	htmlBody, textBody, err := w.renderer.RenderDesign(json.RawMessage(row.Content), data)
	if err != nil {
		return 0, w.failJob(ctx, row, err)
	}

	if row.TrackClicks {
		htmlBody = delivery.RewriteLinks(htmlBody, w.cfg.TrackingBaseURL, func(target string) (string, error) {
			linkToken, err := w.tokens.IssueClick(row.ID, row.OrganizationID, row.CampaignID, row.ContactID, row.TrackingID, target)
			if err == nil {
				if _, insertErr := w.pool.Exec(ctx, `
					INSERT INTO email_tracking_links
						(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
						 tracking_id, link_token, destination_url)
					SELECT crt.organization_id, crt.campaign_id, crt.recipient_id, crt.contact_id,
					       crt.delivery_job_id, crt.tracking_id, $1, $2
					FROM campaign_recipient_tracking crt
					WHERE crt.delivery_job_id = $3
					ON CONFLICT (delivery_job_id, destination_url) DO UPDATE
					SET link_token = EXCLUDED.link_token,
					    tracking_id = EXCLUDED.tracking_id
				`, linkToken, target, row.ID); insertErr != nil {
					w.logger.Warn("create recipient tracking link", "job_id", row.ID, "error", insertErr)
				}
			}
			return linkToken, err
		})
	}

	if row.TrackOpens {
		trackingToken, err := w.tokens.IssueTracking(row.ID, row.OrganizationID, row.CampaignID, row.ContactID, row.TrackingID)
		if err == nil {
			pixel := fmt.Sprintf(`<img src="%s/t/open/%s.gif" width="1" height="1" alt="" style="display:block;width:1px;height:1px;border:0;">`,
				strings.TrimRight(w.cfg.TrackingBaseURL, "/"), trackingToken)
			htmlBody = appendBeforeBodyClose(htmlBody, pixel)
		}
	}

	address := senderPostalAddress(row)
	textBody += "\n\nYou are receiving this email because you subscribed to updates from " + row.SenderCompany + ".\n"
	if address != "" {
		textBody += address + "\n"
	}
	if strings.TrimSpace(row.SenderFooterText) != "" {
		textBody += strings.TrimSpace(row.SenderFooterText) + "\n"
	}
	if strings.TrimSpace(row.SenderWebsite) != "" {
		textBody += "Website: " + strings.TrimSpace(row.SenderWebsite) + "\n"
	}
	if strings.TrimSpace(row.SenderSupportEmail) != "" {
		textBody += "Support: " + strings.TrimSpace(row.SenderSupportEmail) + "\n"
	}
	textBody += "Unsubscribe: " + unsubscribeURL + "\n"

	sender := row.SenderEmail
	if row.SenderName != "" {
		sender = fmt.Sprintf("%s <%s>", row.SenderName, row.SenderEmail)
	}

	headers := map[string]string{
		"List-Unsubscribe":      "<" + unsubscribeURL + ">",
		"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
		"X-Campaign-ID":         row.CampaignID,
	}
	if row.ReplyTo != "" {
		headers["Reply-To"] = row.ReplyTo
	}

	message := delivery.Message{
		ID:            row.MessageID,
		WorkspaceID:   row.OrganizationID,
		CampaignID:    row.CampaignID,
		RecipientID:   row.RecipientID,
		DeliveryJobID: row.ID,
		From:          sender,
		To:            row.Email,
		Subject:       row.Subject,
		HTML:          htmlBody,
		Text:          textBody,
		Headers:       headers,
	}
	verpClaims := delivery.VERPClaims{
		WorkspaceID: row.OrganizationID,
		CampaignID:  row.CampaignID,
		Recipient:   strings.ToLower(row.Email),
	}
	verpToken, err := delivery.NewVERPToken(w.cfg.JWTSecret, verpClaims)
	if err != nil {
		return 0, w.failJob(ctx, row, fmt.Errorf("create signed VERP token: %w", err))
	}
	message.EnvelopeFrom, err = delivery.FormatVERPReturnPath(w.cfg.BounceDomain, verpToken)
	if err != nil {
		return 0, w.failJob(ctx, row, fmt.Errorf("format VERP return path: %w", err))
	}
	tag, err := w.pool.Exec(ctx, `
		INSERT INTO delivery_verp_tokens
			(token, organization_id, campaign_id, delivery_job_id, contact_id, email)
		VALUES ($1, $2, $3, $4, $5, lower($6))
		ON CONFLICT (token) DO UPDATE SET token = EXCLUDED.token
		WHERE delivery_verp_tokens.organization_id = EXCLUDED.organization_id
		  AND delivery_verp_tokens.campaign_id = EXCLUDED.campaign_id
		  AND delivery_verp_tokens.delivery_job_id = EXCLUDED.delivery_job_id
		  AND lower(delivery_verp_tokens.email) = lower(EXCLUDED.email)
	`, verpToken, row.OrganizationID, row.CampaignID, row.ID, row.ContactID, row.Email)
	if err != nil {
		return 0, w.failJob(ctx, row, fmt.Errorf("persist signed VERP token mapping: %w", err))
	}
	if tag.RowsAffected() == 0 {
		return 0, w.failJob(ctx, row, errors.New("signed VERP token conflicts with a different delivery"))
	}
	message.DKIM, err = delivery.LoadDKIMConfig(ctx, w.pool, row.OrganizationID, row.SenderEmail, w.cfg.DKIMEncryptionKey)
	if err != nil {
		return w.handleSendFailure(ctx, row, fmt.Errorf("load dkim signing key: %w", err))
	}
	if err := requireDKIMForCampaignTransport(
		w.cfg.CampaignTransport,
		row.SenderEmail,
		message.DKIM,
		w.cfg.KumoDKIMConfigFile,
	); err != nil {
		return 0, w.failJob(ctx, row, err)
	}

	if blocked, reason := w.deliveryEgressBlockedForRecipient(ctx, row.Email); blocked {
		w.recordJourneyEvent(ctx, row, "deferred_by_sendwise", "sendwise",
			"Outbound SMTP egress blocked: "+reason, nil, nil, nil)
		delay := w.cfg.DeliveryEgressCheckInterval
		if delay <= 0 {
			delay = 15 * time.Minute
		}
		return 0, w.deferWithoutAge(ctx, row, delay, "outbound SMTP egress blocked")
	}

	// Per-domain concurrency: limit simultaneous outbound connections per
	// recipient domain to protect sender reputation.
	if !w.acquireDomainSlot(recipientDomain) {
		return 30 * time.Second, fmt.Errorf("domain %s concurrency limit reached", recipientDomain)
	}
	defer w.releaseDomainSlot(recipientDomain)

	deferred, _, err = w.reserveCampaignQuota(ctx, row)
	if err != nil {
		return 30 * time.Second, err
	}
	if deferred {
		w.recordJourneyEvent(ctx, row, "deferred_by_sendwise", "sendwise",
			"sending quota reached", nil, nil, nil)
		return 0, nil
	}

	// Cap- and quota-deferred jobs clear this clock before they are resumed.
	if allowed, until := w.smtpBreaker.Allow(time.Now()); !allowed {
		return 0, w.deferWithoutAge(ctx, row, time.Until(until), "smtp circuit breaker open")
	}
	attemptNum := row.Attempts + 1
	w.recordJourneyEvent(ctx, row, "smtp_attempt", "sendwise",
		"campaign delivery attempt started", nil, &attemptNum, nil)
	result, err := w.transport.Send(ctx, message)
	if err != nil {
		var dailyLimit *delivery.DailyVolumeLimitError
		if errors.As(err, &dailyLimit) {
			delay := dailyLimit.RetryAfter
			if delay <= 0 {
				delay = time.Hour
			}
			return 0, w.deferWithoutAge(ctx, row, delay, "KumoMTA daily volume cap reached")
		}
		var globalRateLimit *delivery.KumoGlobalRateLimitError
		if errors.As(err, &globalRateLimit) {
			delay := globalRateLimit.RetryAfter
			if delay <= 0 {
				delay = time.Second
			}
			return 0, w.deferWithoutAge(ctx, row, delay, "KumoMTA global message-rate limit reached")
		}
		if delivery.IsInfrastructureError(err) {
			until, opened := w.smtpBreaker.Failure(time.Now())
			if opened {
				observability.SMTPBreakerOpen.Set(1)
				w.logger.Warn("SMTP circuit breaker opened",
					"failure_threshold", smtpBreakerFailureThreshold,
					"failure_window", smtpBreakerFailureWindow.String(),
					"cooldown", time.Until(until).Round(time.Second).String(),
				)
			}
			return 0, w.deferInfrastructureFailure(ctx, row, err, until)
		}
		w.closeSMTPBreaker()
		return w.handleSendFailure(ctx, row, err)
	}
	w.closeSMTPBreaker()

	if err := w.recordSubmission(ctx, row, result); err != nil {
		return 30 * time.Second, err
	}

	observability.DeliveryJobs.WithLabelValues("submitted").Inc()
	w.maybeCompleteCampaign(ctx, row.CampaignID, row.OrganizationID)
	return 0, nil
}

func (w *Worker) ensureRecipientTracking(ctx context.Context, row *jobRow) (string, error) {
	var trackingID string
	err := w.pool.QueryRow(ctx, `
		INSERT INTO campaign_recipient_tracking
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			 tracking_id, email, delivery_status, queued_at)
		SELECT r.organization_id, r.campaign_id, r.id, r.contact_id, dj.id,
		       'trk_' || encode(gen_random_bytes(24), 'hex'), r.email, dj.status, dj.created_at
		FROM campaign_recipients r
		JOIN delivery_jobs dj
		  ON dj.campaign_id = r.campaign_id AND dj.contact_id = r.contact_id
		WHERE dj.id = $1::uuid
		ON CONFLICT (campaign_id, contact_id) DO UPDATE
		SET delivery_job_id = EXCLUDED.delivery_job_id,
		    email = EXCLUDED.email,
		    updated_at = now()
		RETURNING campaign_recipient_tracking.tracking_id
	`, row.ID).Scan(&trackingID)
	if err != nil {
		return "", fmt.Errorf("ensure campaign recipient tracking: %w", err)
	}
	return trackingID, nil
}

func (w *Worker) loadJob(ctx context.Context, jobID string) (*jobRow, error) {
	var row jobRow
	err := w.pool.QueryRow(ctx, `
		SELECT dj.id, dj.organization_id, dj.campaign_id, COALESCE(cr.id::text, ''),
		       dj.contact_id, dj.message_id,
		       dj.status, dj.attempts, dj.max_attempts,
		       COALESCE(c.email, cr.email, '') AS email,
		       COALESCE(c.first_name, ''), COALESCE(c.last_name, ''),
		       COALESCE(c.status, 'missing'), COALESCE(c.custom_fields, '{}'::jsonb),
		       cp.subject, cp.preview_text, cp.sender_name, cp.sender_email,
		       COALESCE(cp.reply_to, ''), cp.content, cp.status, cp.delivery_deadline_at,
		       cp.track_opens, cp.track_clicks, o.name,
		       COALESCE(cp.sender_postal_address, ''),
		       COALESCE(sp.company_name, ''), COALESCE(sp.street_address, ''),
		       COALESCE(sp.city, ''), COALESCE(sp.region, ''), COALESCE(sp.postal_code, ''),
		       COALESCE(sp.country, ''), COALESCE(sp.website, ''), COALESCE(sp.support_email, ''),
		       COALESCE(sp.footer_text, ''), COALESCE(sp.social_links, '[]'::jsonb),
		       dj.warmup_reserved_on, COALESCE(dj.quota_reservation_id::text, ''),
		       dj.quota_deferred, dj.created_at, dj.failure_started_at,
		       COALESCE(crt.tracking_id, '')
		FROM delivery_jobs dj
		JOIN campaigns cp ON cp.id = dj.campaign_id
		JOIN organizations o ON o.id = dj.organization_id
		LEFT JOIN sender_profiles sp ON sp.organization_id = dj.organization_id
		LEFT JOIN contacts c ON c.id = dj.contact_id
		LEFT JOIN campaign_recipients cr
		       ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
		LEFT JOIN campaign_recipient_tracking crt
		       ON crt.delivery_job_id = dj.id
		WHERE dj.id = $1::uuid
	`, jobID).Scan(
		&row.ID, &row.OrganizationID, &row.CampaignID, &row.RecipientID, &row.ContactID, &row.MessageID,
		&row.Status, &row.Attempts, &row.MaxAttempts,
		&row.Email, &row.FirstName, &row.LastName,
		&row.ContactStatus, &row.CustomFields,
		&row.Subject, &row.PreviewText, &row.SenderName, &row.SenderEmail,
		&row.ReplyTo, &row.Content, &row.CampaignStatus, &row.CampaignDeadlineAt,
		&row.TrackOpens, &row.TrackClicks, &row.Organization,
		&row.SenderPostalAddress,
		&row.SenderCompany, &row.SenderStreet, &row.SenderCity, &row.SenderRegion,
		&row.SenderPostalCode, &row.SenderCountry, &row.SenderWebsite, &row.SenderSupportEmail,
		&row.SenderFooterText, &row.SenderSocialLinks,
		&row.WarmupReservedOn,
		&row.QuotaReservationID, &row.QuotaDeferred,
		&row.CreatedAt, &row.FailureStartedAt, &row.TrackingID,
	)
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (w *Worker) recordSubmission(ctx context.Context, row *jobRow, result *delivery.Result) error {
	transportMessageID := result.MessageID
	if transportMessageID == "" {
		transportMessageID = row.MessageID
	}

	retryCtx := context.WithoutCancel(ctx)
	retryDelay := time.Second
	for {
		attemptCtx, cancel := context.WithTimeout(retryCtx, 5*time.Second)
		var err error
		if w.cfg.CampaignTransport == "kumomta" {
			err = w.recordKumoSubmission(attemptCtx, row, transportMessageID)
		} else {
			var tag pgconn.CommandTag
			tag, err = w.pool.Exec(attemptCtx, `
		UPDATE delivery_jobs
		SET status = 'submitted',
		    attempts = attempts + CASE WHEN status = 'submitted' THEN 0 ELSE 1 END,
		    accepted_at = COALESCE(accepted_at, now()),
		    transport_message_id = COALESCE(transport_message_id, $2::text),
		    quota_deferred = false,
		    failure_started_at = NULL,
		    processing_started_at = NULL,
		    last_error = NULL,
		    updated_at = now()
		WHERE id = $1::uuid
	`, row.ID, transportMessageID)
			if err == nil && tag.RowsAffected() != 1 {
				err = errors.New("delivery job row was not updated")
			}
		}
		cancel()
		if err == nil {
			break
		}
		w.logger.Error("transport accepted but delivery submission is not durable; retrying",
			"job_id", row.ID, "error", err, "retry_in", retryDelay.String())
		time.Sleep(retryDelay)
		if retryDelay < 30*time.Second {
			retryDelay *= 2
			if retryDelay > 30*time.Second {
				retryDelay = 30 * time.Second
			}
		}
	}

	if w.cfg.CampaignTransport != "kumomta" {
		if err := w.recordSubmissionTracking(ctx, row, transportMessageID); err != nil {
			w.logger.Warn("record post-submission delivery bookkeeping", "job_id", row.ID, "error", err)
		}
	}
	return nil
}

func (w *Worker) recordKumoSubmission(ctx context.Context, row *jobRow, transportMessageID string) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin KumoMTA accepted-submission transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	var jobStatus, ledgerState string
	if err := tx.QueryRow(ctx, `
		SELECT dj.status, ledger.state
		FROM delivery_jobs dj
		JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
		WHERE dj.id = $1::uuid
		FOR UPDATE OF dj, ledger
	`, row.ID).Scan(&jobStatus, &ledgerState); err != nil {
		return fmt.Errorf("lock KumoMTA accepted-submission rows: %w", err)
	}
	if jobStatus == "cancelled" {
		if err := delivery.ConsumeKumoDailyReservation(ctx, tx, row.ID); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit cancelled KumoMTA submission: %w", err)
		}
		return nil
	}
	if jobStatus == "submitted" && ledgerState == "accepted" {
		return nil
	}
	if jobStatus != "processing" || ledgerState != "in_flight" {
		return fmt.Errorf("KumoMTA accepted submission has unexpected job/ledger state %q/%q",
			jobStatus, ledgerState)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE kumomta_submission_ledger
		SET state = 'accepted', updated_at = now()
		WHERE delivery_job_id = $1::uuid AND state = 'in_flight'
	`, row.ID)
	if err != nil {
		return fmt.Errorf("mark KumoMTA submission accepted: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("KumoMTA accepted submission has no active ledger reservation")
	}
	tag, err = tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'submitted',
		    attempts = attempts + CASE WHEN status = 'submitted' THEN 0 ELSE 1 END,
		    accepted_at = COALESCE(accepted_at, now()),
		    transport_message_id = COALESCE(transport_message_id, $2::text),
		    quota_deferred = false,
		    failure_started_at = NULL,
		    processing_started_at = NULL,
		    last_error = NULL,
		    updated_at = now()
		WHERE id = $1::uuid
	`, row.ID, transportMessageID)
	if err != nil {
		return fmt.Errorf("mark KumoMTA delivery job submitted: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("KumoMTA delivery job row was not updated")
	}
	if err := w.recordSubmissionTrackingTx(ctx, tx, row, transportMessageID, true); err != nil {
		return fmt.Errorf("record confirmed KumoMTA submission tracking: %w", err)
	}
	if err := delivery.ConsumeKumoDailyReservation(ctx, tx, row.ID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit KumoMTA accepted-submission transaction: %w", err)
	}
	return nil
}

func (w *Worker) recordSubmissionTracking(ctx context.Context, row *jobRow, transportMessageID string) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin post-submission bookkeeping: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := w.recordSubmissionTrackingTx(ctx, tx, row, transportMessageID, false); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit post-submission bookkeeping: %w", err)
	}
	return nil
}

func (w *Worker) recordSubmissionTrackingTx(
	ctx context.Context,
	tx pgx.Tx,
	row *jobRow,
	transportMessageID string,
	deduplicateKumoStats bool,
) error {
	if row.QuotaReservationID != "" {
		if err := quota.Retain(ctx, tx, quota.StreamMarketing, quota.SourceCampaignDelivery, row.QuotaReservationID); err != nil {
			return fmt.Errorf("retain submitted campaign quota: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE delivery_jobs
			SET quota_reservation_id = NULL, updated_at = now()
			WHERE id = $1::uuid
			  AND status = 'submitted'
			  AND quota_reservation_id = $2::uuid
		`, row.ID, row.QuotaReservationID); err != nil {
			return fmt.Errorf("clear retained campaign quota reservation: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipient_tracking
		SET delivery_status = 'submitted',
		    accepted_at = COALESCE(accepted_at, now()),
		    updated_at = now()
		WHERE delivery_job_id = $1::uuid
		  AND organization_id = $2::uuid
	`, row.ID, row.OrganizationID); err != nil {
		return fmt.Errorf("update recipient tracking submission: %w", err)
	}

	acceptedEvent, err := tx.Exec(ctx, `
		INSERT INTO email_tracking_events
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			 tracking_id, event_type, event_metadata, event_hash)
		SELECT $1::uuid, $2::uuid, recipient_id, $3::uuid, $4::uuid,
		       tracking_id, 'accepted'::text, '{}'::jsonb,
		       md5($4::uuid::text || ':accepted')
		FROM campaign_recipient_tracking
		WHERE delivery_job_id = $4::uuid
		ON CONFLICT DO NOTHING
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID)
	if err != nil {
		return fmt.Errorf("record recipient tracking submission: %w", err)
	}
	if err := w.recordJourneyEventTx(ctx, tx, deliveryjourney.Event{
		OrganizationID: row.OrganizationID,
		JobID:          row.ID,
		Type:           "submitted_to_mail_server",
		Source:         "sendwise",
		SourceEventID:  "smtp-accepted:" + row.ID,
		EventHash:      "smtp-accepted:" + row.ID,
		OccurredAt:     time.Now().UTC(),
		Metadata:       json.RawMessage(`{"smtp_accepted":true}`),
	}); err != nil {
		return fmt.Errorf("record submitted delivery journey event: %w", err)
	}

	// The stable accepted-event hash de-duplicates legacy Kumo rows and their aggregate counters.
	if !deduplicateKumoStats || acceptedEvent.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sending_domain_daily_stats
				(organization_id, domain, sending_day, reserved_count, successful_count)
			VALUES ($1::uuid, lower($2::text), CURRENT_DATE, 0, 1)
			ON CONFLICT (organization_id, domain, sending_day)
			DO UPDATE SET successful_count = sending_domain_daily_stats.successful_count + 1,
			              updated_at = now()
		`, row.OrganizationID, domainOf(row.SenderEmail)); err != nil {
			return fmt.Errorf("record successful sending-domain delivery: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipients
		SET status = 'submitted', message_id = $3::text
		WHERE campaign_id = $1::uuid AND contact_id = $2::uuid
	`, row.CampaignID, row.ContactID, transportMessageID); err != nil {
		return fmt.Errorf("mark recipient submitted: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO message_events
			(organization_id, campaign_id, contact_id, delivery_job_id, event_type, metadata)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'submitted'::text, '{}'::jsonb)
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID); err != nil {
		return fmt.Errorf("record submitted event: %w", err)
	}

	if !deduplicateKumoStats || acceptedEvent.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO usage_records (organization_id, metric, quantity)
			VALUES ($1::uuid, 'email_submitted'::text, 1)
		`, row.OrganizationID); err != nil {
			return fmt.Errorf("record usage: %w", err)
		}
	}

	return nil
}

func (w *Worker) handleSendFailure(ctx context.Context, row *jobRow, sendErr error) (time.Duration, error) {
	if delivery.IsTerminal(sendErr) {
		return 0, w.failJob(ctx, row, sendErr)
	}
	attempts := row.Attempts + 1
	smtpCode := delivery.ExtractSMTPCode(sendErr)
	bounceType, permanent := delivery.ClassifyBounce(sendErr, smtpCode)
	if w.cfg.CampaignTransport == "kumomta" {
		bounceType, permanent = delivery.BounceSoft, false
	}

	if permanent {
		if bounceType == delivery.BounceHard {
			if err := w.suppressContact(ctx, row.OrganizationID, row.Email, "hard_bounce", "smtp"); err != nil {
				w.logger.Warn("suppress contact after hard bounce", "job_id", row.ID, "email", row.Email, "error", err)
			}
		}
		return 0, w.bounceJob(ctx, row, sendErr, bounceType, smtpCode)
	}

	if w.cfg.CampaignTransport == "kumomta" && attempts >= kumoRetryMaxAttempts {
		return 0, w.deadLetterJob(ctx, row, "kumomta_retry_attempts_exceeded",
			fmt.Errorf("message exceeded %d KumoMTA retry attempts: %w", kumoRetryMaxAttempts, sendErr))
	}
	if attempts >= row.MaxAttempts && w.cfg.CampaignTransport != "kumomta" {
		return 0, w.deadLetterJob(ctx, row, "max_attempts_exceeded", sendErr)
	}

	delay := backoff(attempts)
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return 30 * time.Second, fmt.Errorf("begin deferred delivery transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	if w.cfg.CampaignTransport == "kumomta" {
		if _, err := tx.Exec(ctx, `
			UPDATE kumomta_submission_ledger
			SET state = 'retryable', updated_at = now()
			WHERE delivery_job_id = $1::uuid AND state = 'in_flight'
		`, row.ID); err != nil {
			return 30 * time.Second, fmt.Errorf("mark KumoMTA submission retryable: %w", err)
		}
		if err := delivery.ConsumeKumoDailyReservation(ctx, tx, row.ID); err != nil {
			return 30 * time.Second, err
		}
	}
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return 30 * time.Second, fmt.Errorf("release campaign quota after delivery failure: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'deferred',
		    attempts = $2,
		    next_attempt_at = now() + $3::interval,
		    failure_started_at = COALESCE(failure_started_at, now()),
		    processing_started_at = NULL,
		    nats_publish_claimed_at = NULL,
		    nats_published_at = NULL,
		    last_error = $4,
		    updated_at = now()
		WHERE id = $1
	`, row.ID, attempts, fmt.Sprintf("%d seconds", int(delay.Seconds())), truncateError(sendErr))
	if err != nil {
		return 30 * time.Second, fmt.Errorf("record deferred job: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return 30 * time.Second, errors.New("delivery job row was not deferred")
	}
	if err := tx.Commit(ctx); err != nil {
		return 30 * time.Second, fmt.Errorf("commit deferred delivery: %w", err)
	}
	if _, err := w.pool.Exec(ctx, `
		UPDATE campaign_recipient_tracking
		SET delivery_status = 'deferred', deferred_at = now(), updated_at = now()
		WHERE delivery_job_id = $1
	`, row.ID); err != nil {
		w.logger.Warn("update recipient tracking deferral", "job_id", row.ID, "error", err)
	}
	var smtpCodeValue *int
	if code, parseErr := strconv.Atoi(smtpCode); parseErr == nil {
		smtpCodeValue = &code
	}
	nextRetryAt := time.Now().Add(delay)
	w.recordJourneyEvent(ctx, row, "deferred_by_recipient", "sendwise",
		truncateError(sendErr), smtpCodeValue, &attempts, &nextRetryAt)
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO email_tracking_events
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id, tracking_id,
			 event_type, event_metadata, event_hash)
		SELECT $1::uuid, $2::uuid, recipient_id, $3::uuid, $4::uuid,
		       tracking_id, 'deferred'::text,
		       jsonb_build_object('error', $5::text, 'attempt', $6::integer),
		       md5($4::uuid::text || ':deferred:' || $6::integer::text)
		FROM campaign_recipient_tracking
		WHERE delivery_job_id = $4::uuid
		ON CONFLICT DO NOTHING
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, truncateError(sendErr), attempts); err != nil {
		w.logger.Warn("record recipient tracking deferral", "job_id", row.ID, "error", err)
	}

	_, _ = w.pool.Exec(ctx, `
		INSERT INTO message_events
			(organization_id, campaign_id, contact_id, delivery_job_id, event_type, metadata)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'deferred'::text,
		        jsonb_build_object('error', $5::text, 'attempt', $6::integer))
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, truncateError(sendErr), attempts)

	observability.DeliveryJobs.WithLabelValues("deferred").Inc()
	w.logger.Warn("delivery deferred",
		"job_id", row.ID,
		"attempt", attempts,
		"retry_in", delay.String(),
		"error", sendErr,
	)
	return 0, nil
}

func (w *Worker) failJob(ctx context.Context, row *jobRow, cause error) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin failure transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	message := truncateError(cause)
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'failed',
		    attempts = attempts + 1,
		    processing_started_at = NULL,
		    last_error = $2,
		    updated_at = now()
		WHERE id = $1
	`, row.ID, message); err != nil {
		return fmt.Errorf("mark job failed: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipients
		SET status = 'failed'
		WHERE campaign_id = $1 AND contact_id = $2
	`, row.CampaignID, row.ContactID); err != nil {
		return fmt.Errorf("mark recipient failed: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO message_events
			(organization_id, campaign_id, contact_id, delivery_job_id, event_type, metadata)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'failed'::text,
		        jsonb_build_object('error', $5::text))
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, message); err != nil {
		return fmt.Errorf("record failed event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipient_tracking
		SET delivery_status = 'failed', failed_at = now(), updated_at = now()
		WHERE delivery_job_id = $1
	`, row.ID); err != nil {
		return fmt.Errorf("update recipient tracking failed: %w", err)
	}
	if err := w.recordJourneyEventTx(ctx, tx, deliveryjourney.Event{
		OrganizationID: row.OrganizationID,
		JobID:          row.ID,
		Type:           "failed",
		Source:         "sendwise",
		SourceEventID:  fmt.Sprintf("failed:%s:%d", row.ID, time.Now().UnixNano()),
		OccurredAt:     time.Now().UTC(),
		Reason:         message,
	}); err != nil {
		return fmt.Errorf("record failed delivery journey event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO email_tracking_events
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			 tracking_id, event_type, event_metadata, event_hash)
		SELECT $1::uuid, $2::uuid, recipient_id, $3::uuid, $4::uuid,
		       tracking_id, 'failed'::text,
		       jsonb_build_object('error', $5::text),
		       md5($4::uuid::text || ':failed')
		FROM campaign_recipient_tracking
		WHERE delivery_job_id = $4::uuid
		ON CONFLICT DO NOTHING
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, message); err != nil {
		return fmt.Errorf("record recipient tracking failed event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit failure: %w", err)
	}

	observability.DeliveryJobs.WithLabelValues("failed").Inc()
	w.logger.Error("delivery failed", "job_id", row.ID, "error", cause)
	w.maybeCompleteCampaign(ctx, row.CampaignID, row.OrganizationID)
	return nil
}

// bounceJob records a permanent delivery failure as a hard bounce.
func (w *Worker) bounceJob(ctx context.Context, row *jobRow, cause error, bounceType delivery.BounceType, smtpCode string) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin bounce transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	message := truncateError(cause)
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'bounced',
		    attempts = attempts + 1,
		    processing_started_at = NULL,
		    bounce_type = $2,
		    smtp_code = $3,
		    last_error = $4,
		    updated_at = now()
		WHERE id = $1
	`, row.ID, bounceType, smtpCode, message); err != nil {
		return fmt.Errorf("mark job bounced: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipients
		SET status = 'bounced'
		WHERE campaign_id = $1 AND contact_id = $2
	`, row.CampaignID, row.ContactID); err != nil {
		return fmt.Errorf("mark recipient bounced: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO message_events
			(organization_id, campaign_id, contact_id, delivery_job_id, event_type, metadata)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'bounced'::text,
		        jsonb_build_object('error', $5::text, 'bounce_type', $6::text, 'smtp_code', $7::text))
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, message, bounceType, smtpCode); err != nil {
		return fmt.Errorf("record bounced event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipient_tracking
		SET delivery_status = 'bounced', bounced_at = now(), updated_at = now()
		WHERE delivery_job_id = $1
	`, row.ID); err != nil {
		return fmt.Errorf("update recipient tracking bounced: %w", err)
	}
	var journeySMTPCode *int
	if code, parseErr := strconv.Atoi(smtpCode); parseErr == nil {
		journeySMTPCode = &code
	}
	if err := w.recordJourneyEventTx(ctx, tx, deliveryjourney.Event{
		OrganizationID: row.OrganizationID,
		JobID:          row.ID,
		Type:           "bounced",
		Source:         "sendwise",
		SourceEventID:  fmt.Sprintf("bounced:%s:%d", row.ID, time.Now().UnixNano()),
		OccurredAt:     time.Now().UTC(),
		SMTPCode:       journeySMTPCode,
		Reason:         message,
	}); err != nil {
		return fmt.Errorf("record bounced delivery journey event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO email_tracking_events
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			 tracking_id, event_type, event_metadata, event_hash)
		SELECT $1::uuid, $2::uuid, recipient_id, $3::uuid, $4::uuid,
		       tracking_id, 'bounced'::text,
		       jsonb_build_object('error', $5::text, 'bounce_type', $6::text, 'smtp_code', $7::text),
		       md5($4::uuid::text || ':bounced')
		FROM campaign_recipient_tracking
		WHERE delivery_job_id = $4::uuid
		ON CONFLICT DO NOTHING
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, message, bounceType, smtpCode); err != nil {
		return fmt.Errorf("record recipient tracking bounced event: %w", err)
	}

	observability.DeliveryJobs.WithLabelValues("bounced").Inc()
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit bounce: %w", err)
	}

	if err := w.checkCampaignReputation(ctx, row.CampaignID, row.OrganizationID); err != nil {
		w.logger.Error("evaluate campaign reputation after bounce", "campaign_id", row.CampaignID, "error", err)
	}
	w.logger.Error("delivery bounced", "job_id", row.ID, "email", row.Email, "bounce_type", bounceType, "error", cause)
	w.maybeCompleteCampaign(ctx, row.CampaignID, row.OrganizationID)
	return nil
}

// deadLetterJob moves an exhausted or aged-out delivery job to the dead-letter
// queue so it can be inspected and manually replayed later.
func (w *Worker) deadLetterJob(ctx context.Context, row *jobRow, reason string, cause error) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin dead-letter transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	message := truncateError(cause)
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return err
	}
	if w.cfg.CampaignTransport == "kumomta" {
		if _, err := tx.Exec(ctx, `
			UPDATE kumomta_submission_ledger
			SET state = 'retryable'::text, updated_at = now()
			WHERE delivery_job_id = $1::uuid
			  AND state IN ('in_flight'::text, 'rejected'::text)
		`, row.ID); err != nil {
			return fmt.Errorf("reset KumoMTA ledger for manual retry: %w", err)
		}
		if err := delivery.ConsumeKumoDailyReservation(ctx, tx, row.ID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'failed',
		    attempts = attempts + 1,
		    dead_lettered_at = now(),
		    processing_started_at = NULL,
		    last_error = $2,
		    updated_at = now()
		WHERE id = $1
	`, row.ID, message); err != nil {
		return fmt.Errorf("mark job dead-lettered: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO dead_letter_queue
			(organization_id, campaign_id, contact_id, delivery_job_id, reason, attempts, last_error)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, reason, row.Attempts+1, message); err != nil {
		return fmt.Errorf("insert dead-letter record: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipients
		SET status = 'failed'
		WHERE campaign_id = $1 AND contact_id = $2
	`, row.CampaignID, row.ContactID); err != nil {
		return fmt.Errorf("mark recipient failed: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO message_events
			(organization_id, campaign_id, contact_id, delivery_job_id, event_type, metadata)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'failed'::text,
		        jsonb_build_object('error', $5::text, 'dead_lettered', true, 'reason', $6::text))
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, message, reason); err != nil {
		return fmt.Errorf("record dead-lettered event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipient_tracking
		SET delivery_status = 'failed', failed_at = now(), updated_at = now()
		WHERE delivery_job_id = $1
	`, row.ID); err != nil {
		return fmt.Errorf("update recipient tracking dead-lettered: %w", err)
	}
	if err := w.recordJourneyEventTx(ctx, tx, deliveryjourney.Event{
		OrganizationID: row.OrganizationID,
		JobID:          row.ID,
		Type:           "failed",
		Source:         "sendwise",
		SourceEventID:  fmt.Sprintf("dead-lettered:%s:%d", row.ID, time.Now().UnixNano()),
		OccurredAt:     time.Now().UTC(),
		Reason:         reason + ": " + message,
	}); err != nil {
		return fmt.Errorf("record dead-letter delivery journey event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO email_tracking_events
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			 tracking_id, event_type, event_metadata, event_hash)
		SELECT $1::uuid, $2::uuid, recipient_id, $3::uuid, $4::uuid,
		       tracking_id, 'failed'::text,
		       jsonb_build_object('error', $5::text, 'dead_lettered', true, 'reason', $6::text),
		       md5($4::uuid::text || ':dead-lettered')
		FROM campaign_recipient_tracking
		WHERE delivery_job_id = $4::uuid
		ON CONFLICT DO NOTHING
	`, row.OrganizationID, row.CampaignID, row.ContactID, row.ID, message, reason); err != nil {
		return fmt.Errorf("record recipient tracking dead-lettered event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit dead-letter: %w", err)
	}

	observability.DeliveryJobs.WithLabelValues("failed").Inc()
	w.logger.Error("delivery dead-lettered", "job_id", row.ID, "email", row.Email, "reason", reason, "error", cause)
	w.maybeCompleteCampaign(ctx, row.CampaignID, row.OrganizationID)
	return nil
}

// suppressContact adds an email address to the organization suppression list.
func (w *Worker) suppressContact(ctx context.Context, organizationID, email, reason, source string) error {
	_, err := w.pool.Exec(ctx, `
		INSERT INTO suppressions (organization_id, email, reason, source)
		VALUES ($1, lower($2), $3, $4)
		ON CONFLICT (organization_id, lower(email)) DO NOTHING
	`, organizationID, email, reason, source)
	if err != nil {
		return fmt.Errorf("insert suppression: %w", err)
	}

	if _, err := w.pool.Exec(ctx, `
		UPDATE contacts
		SET status = 'suppressed', updated_at = now()
		WHERE organization_id = $1 AND lower(email) = lower($2)
	`, organizationID, email); err != nil {
		return fmt.Errorf("mark contact suppressed: %w", err)
	}

	observability.DeliveryJobs.WithLabelValues("suppressed").Inc()
	w.logger.Info("contact suppressed", "organization_id", organizationID, "email", email, "reason", reason, "source", source)
	return nil
}

// checkTenantQuota enforces daily email quotas and abuse pauses.
func (w *Worker) checkTenantQuota(ctx context.Context, organizationID string) error {
	var workspaceStatus string
	if err := w.pool.QueryRow(ctx, `
		SELECT status FROM organizations WHERE id = $1
	`, organizationID).Scan(&workspaceStatus); err != nil {
		if err == pgx.ErrNoRows {
			return errors.New("workspace is unavailable")
		}
		return fmt.Errorf("load workspace status: %w", err)
	}
	if workspaceStatus == "suspended" {
		return fmt.Errorf("%w: %s", errWorkspaceSuspended, workspaceStatus)
	}
	if workspaceStatus != "active" {
		return fmt.Errorf("workspace is %s", workspaceStatus)
	}
	var pausedUntil *time.Time
	if err := w.pool.QueryRow(ctx, `
		SELECT paused_until
		FROM organization_settings
		WHERE organization_id = $1
	`, organizationID).Scan(&pausedUntil); err != nil {
		if err == pgx.ErrNoRows {
			return nil
		}
		return fmt.Errorf("load organization settings: %w", err)
	}

	if pausedUntil != nil && pausedUntil.After(time.Now()) {
		return fmt.Errorf("organization sending paused until %s", pausedUntil.Format(time.RFC3339))
	}
	return nil
}

func (w *Worker) reserveCampaignQuota(ctx context.Context, row *jobRow) (bool, time.Time, error) {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("begin campaign quota reservation: %w", err)
	}
	defer tx.Rollback(ctx)

	var domainID string
	if err := tx.QueryRow(ctx, `
		SELECT id::text FROM sending_domains
		WHERE organization_id = $1 AND lower(domain) = lower($2)
		  AND status = 'verified' AND NOT owner_conflict
		  AND admin_disabled_at IS NULL
		ORDER BY created_at
		LIMIT 1
		FOR UPDATE
	`, row.OrganizationID, domainOf(row.SenderEmail)).Scan(&domainID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, time.Time{}, quota.ErrDomainNotFound
		}
		return false, time.Time{}, fmt.Errorf("find verified campaign sending domain: %w", err)
	}

	reservationID := row.QuotaReservationID
	if reservationID == "" {
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&reservationID); err != nil {
			return false, time.Time{}, fmt.Errorf("create campaign quota reservation id: %w", err)
		}
	}
	_, err = quota.Reserve(
		ctx, tx, domainID, quota.StreamMarketing, quota.SourceCampaignDelivery,
		reservationID, 1, int64(w.cfg.PlatformMaxDomainRate),
	)
	if err != nil {
		var exceeded *quota.ExceededError
		if !errors.As(err, &exceeded) {
			return false, time.Time{}, err
		}
		warmupTag, warmupErr := tx.Exec(ctx, `
			UPDATE delivery_jobs SET warmup_reserved_on = NULL
			WHERE id = $1 AND warmup_reserved_on = CURRENT_DATE
		`, row.ID)
		if warmupErr != nil {
			return false, time.Time{}, fmt.Errorf("release warm-up slot after quota deferral: %w", warmupErr)
		}
		if warmupTag.RowsAffected() > 0 {
			if _, err := tx.Exec(ctx, `
				UPDATE sending_domain_daily_stats
				SET reserved_count = GREATEST(reserved_count - 1, 0), updated_at = now()
				WHERE organization_id = $1 AND lower(domain) = lower($2)
				  AND sending_day = CURRENT_DATE
			`, row.OrganizationID, domainOf(row.SenderEmail)); err != nil {
				return false, time.Time{}, fmt.Errorf("release warm-up usage after quota deferral: %w", err)
			}
		}
		if _, updateErr := tx.Exec(ctx, `
			UPDATE delivery_jobs
			SET status = 'deferred', next_attempt_at = $2, quota_deferred = true,
			    failure_started_at = NULL, processing_started_at = NULL,
			    nats_publish_claimed_at = NULL, nats_published_at = NULL,
			    quota_reservation_id = NULL, last_error = $3, updated_at = now()
			WHERE id = $1 AND status IN ('queued', 'processing', 'deferred')
		`, row.ID, exceeded.ResetAt, exceeded.Error()); updateErr != nil {
			return false, time.Time{}, fmt.Errorf("defer campaign delivery for quota: %w", updateErr)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, time.Time{}, fmt.Errorf("commit campaign quota deferral: %w", err)
		}
		row.QuotaDeferred = true
		row.QuotaReservationID = ""
		return true, exceeded.ResetAt, nil
	}

	tag, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET quota_reservation_id = $2, quota_deferred = false, updated_at = now()
		WHERE id = $1 AND status IN ('queued', 'processing', 'deferred')
	`, row.ID, reservationID)
	if err != nil {
		return false, time.Time{}, fmt.Errorf("save campaign quota reservation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if err := quota.Release(ctx, tx, quota.StreamMarketing, quota.SourceCampaignDelivery, reservationID); err != nil {
			return false, time.Time{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, time.Time{}, fmt.Errorf("commit unused campaign quota reservation: %w", err)
		}
		return true, time.Now(), nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, time.Time{}, fmt.Errorf("commit campaign quota reservation: %w", err)
	}
	row.QuotaReservationID = reservationID
	row.QuotaDeferred = false
	return false, time.Time{}, nil
}

func (w *Worker) releaseCampaignQuota(ctx context.Context, row *jobRow) error {
	if row.QuotaReservationID == "" {
		return nil
	}
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin campaign quota release: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit campaign quota release: %w", err)
	}
	row.QuotaReservationID = ""
	return nil
}

func (w *Worker) releaseCampaignQuotaTx(ctx context.Context, tx pgx.Tx, row *jobRow) error {
	if row.QuotaReservationID == "" {
		return nil
	}
	if err := quota.Release(ctx, tx, quota.StreamMarketing, quota.SourceCampaignDelivery, row.QuotaReservationID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs SET quota_reservation_id = NULL
		WHERE id = $1 AND quota_reservation_id = $2
	`, row.ID, row.QuotaReservationID); err != nil {
		return fmt.Errorf("clear campaign quota reservation: %w", err)
	}
	return nil
}

func (w *Worker) releaseWarmupReservation(ctx context.Context, row *jobRow) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin warm-up reservation release: %w", err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET warmup_reserved_on = NULL, updated_at = now()
		WHERE id = $1 AND warmup_reserved_on = CURRENT_DATE
	`, row.ID)
	if err != nil {
		return fmt.Errorf("clear expired job warm-up reservation: %w", err)
	}
	if tag.RowsAffected() > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE sending_domain_daily_stats
			SET reserved_count = GREATEST(reserved_count - 1, 0), updated_at = now()
			WHERE organization_id = $1 AND lower(domain) = lower($2)
			  AND sending_day = CURRENT_DATE
		`, row.OrganizationID, domainOf(row.SenderEmail)); err != nil {
			return fmt.Errorf("release expired job warm-up usage: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit warm-up reservation release: %w", err)
	}
	return nil
}

func (w *Worker) reserveWarmupSlot(ctx context.Context, row *jobRow) (bool, error) {
	domain := strings.ToLower(domainOf(row.SenderEmail))
	if domain == "" {
		return false, fmt.Errorf("campaign sender email has no domain")
	}

	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin warm-up reservation: %w", err)
	}
	defer tx.Rollback(ctx)

	var alreadyReserved bool
	var currentDate time.Time
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(warmup_reserved_on = CURRENT_DATE, false), CURRENT_DATE
		FROM delivery_jobs
		WHERE id = $1
		FOR UPDATE
	`, row.ID).Scan(&alreadyReserved, &currentDate); err != nil {
		return false, fmt.Errorf("read warm-up reservation: %w", err)
	}
	if alreadyReserved {
		return false, tx.Commit(ctx)
	}

	var warmupProfile string
	var overrideValue pgtype.Int4
	var overrideExpiresAt pgtype.Timestamptz
	var graduatedAt pgtype.Timestamptz
	var warmupDomainID string
	var dailyDefault, dailyOverride pgtype.Int8
	var unlimited bool
	var now time.Time
	if err := tx.QueryRow(ctx, `
		SELECT sd.id::text, sd.warmup_profile, sd.warmup_daily_cap_override,
		       sd.warmup_override_expires_at, sd.warmup_graduated_at,
		       pd.daily_limit, dq.daily_limit,
		       COALESCE(dq.unlimited, false), now()
		FROM sending_domains sd
		LEFT JOIN platform_quota_defaults pd ON pd.stream = 'marketing'
		LEFT JOIN domain_quotas dq ON dq.domain_id = sd.id AND dq.stream = 'marketing'
		WHERE sd.organization_id = $1 AND lower(sd.domain) = $2
		ORDER BY sd.created_at
		LIMIT 1
	`, row.OrganizationID, domain).Scan(
		&warmupDomainID, &warmupProfile, &overrideValue, &overrideExpiresAt,
		&graduatedAt,
		&dailyDefault, &dailyOverride, &unlimited, &now,
	); err != nil && err != pgx.ErrNoRows {
		return false, fmt.Errorf("load sending-domain warm-up profile: %w", err)
	}
	if warmupProfile == "" {
		warmupProfile = "standard"
	}
	var revoked bool
	var reputation domainwarmup.Reputation
	if warmupDomainID != "" {
		revoked, reputation, err = domainwarmup.RevokeIfUnsafe(ctx, tx, warmupDomainID)
		if err != nil {
			return false, fmt.Errorf("check warm-up graduation reputation: %w", err)
		}
	}
	if revoked {
		graduatedAt.Valid = false
		w.logger.Warn("warm-up graduation automatically revoked",
			"domain", domain,
			"bounce_rate_7_days", reputation.BounceRate,
			"complaint_rate_7_days", reputation.ComplaintRate,
		)
	}
	var successfulDays int
	qualifiedDayFilter := ""
	if warmupProfile == "accelerated" {
		qualifiedDayFilter = " AND bounce_count::numeric / NULLIF(successful_count, 0) < 0.02"
	}
	if err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM sending_domain_daily_stats
		WHERE organization_id = $1 AND domain = $2
		  AND sending_day < CURRENT_DATE AND successful_count > 0
	`+qualifiedDayFilter, row.OrganizationID, domain).Scan(&successfulDays); err != nil {
		return false, fmt.Errorf("count successful warm-up days: %w", err)
	}
	curveCap := delivery.WarmupDailyCap(warmupProfile, w.cfg.WarmupStartPerDay, w.cfg.WarmupGrowthFactor, w.cfg.MaxDailyEmails, successfulDays)
	var dailyQuota *int64
	if !unlimited {
		effectiveDailyQuota := dailyOverride
		if !effectiveDailyQuota.Valid {
			effectiveDailyQuota = dailyDefault
		}
		if effectiveDailyQuota.Valid {
			dailyQuota = &effectiveDailyQuota.Int64
		}
	}
	if graduatedAt.Valid {
		curveCap = delivery.GraduatedWarmupDailyCap(dailyQuota, unlimited)
	}
	var override *int
	if overrideValue.Valid {
		value := int(overrideValue.Int32)
		override = &value
	}
	var expiresAt *time.Time
	if overrideExpiresAt.Valid {
		expiresAt = &overrideExpiresAt.Time
	}
	cap := delivery.EffectiveWarmupDailyCap(
		curveCap, override, expiresAt, now, dailyQuota, unlimited,
	)

	if _, err := tx.Exec(ctx, `
		INSERT INTO sending_domain_daily_stats (organization_id, domain, sending_day)
		VALUES ($1, $2, CURRENT_DATE)
		ON CONFLICT (organization_id, domain, sending_day) DO NOTHING
	`, row.OrganizationID, domain); err != nil {
		return false, fmt.Errorf("create warm-up usage row: %w", err)
	}

	var reserved int
	if err := tx.QueryRow(ctx, `
		SELECT reserved_count
		FROM sending_domain_daily_stats
		WHERE organization_id = $1 AND domain = $2 AND sending_day = CURRENT_DATE
		FOR UPDATE
	`, row.OrganizationID, domain).Scan(&reserved); err != nil {
		return false, fmt.Errorf("load warm-up usage: %w", err)
	}
	if reserved >= cap {
		if _, err := tx.Exec(ctx, `
			UPDATE delivery_jobs
			SET status = 'deferred',
			    next_attempt_at = date_trunc('day', now()) + interval '1 day',
			    failure_started_at = NULL, processing_started_at = NULL,
			    nats_publish_claimed_at = NULL,
			    nats_published_at = NULL,
			    last_error = 'sending domain warm-up daily cap reached',
			    updated_at = now()
			WHERE id = $1 AND status IN ('queued', 'processing', 'deferred')
		`, row.ID); err != nil {
			return false, fmt.Errorf("defer job beyond warm-up cap: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit warm-up deferral: %w", err)
		}
		return true, nil
	}

	if _, err := tx.Exec(ctx, `
		UPDATE sending_domain_daily_stats
		SET reserved_count = reserved_count + 1, updated_at = now()
		WHERE organization_id = $1 AND domain = $2 AND sending_day = CURRENT_DATE
	`, row.OrganizationID, domain); err != nil {
		return false, fmt.Errorf("reserve warm-up slot: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET warmup_reserved_on = CURRENT_DATE, updated_at = now()
		WHERE id = $1
	`, row.ID); err != nil {
		return false, fmt.Errorf("mark warm-up reservation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit warm-up reservation: %w", err)
	}
	return false, nil
}

func warmupDailyCap(start int, growth float64, maximum, successfulDays int) int {
	return delivery.WarmupDailyCap("standard", start, growth, maximum, successfulDays)
}

func (w *Worker) recipientLimiter(domain string) *rate.Limiter {
	domain = strings.ToLower(domain)
	w.domainMu.Lock()
	defer w.domainMu.Unlock()
	if limiter := w.recipientRates[domain]; limiter != nil {
		return limiter
	}

	perSecond := w.cfg.RecipientDomainDefault
	parts := strings.Split(domain, ".")
	for i := 0; i < len(parts); i++ {
		if configured := w.cfg.RecipientDomainRates[strings.Join(parts[i:], ".")]; configured > 0 {
			perSecond = configured
			break
		}
	}
	limiter := rate.NewLimiter(rate.Limit(perSecond), 1)
	w.recipientRates[domain] = limiter
	return limiter
}

func completeSenderProfile(row *jobRow) bool {
	return strings.TrimSpace(row.SenderCompany) != "" &&
		strings.TrimSpace(row.SenderWebsite) != "" &&
		strings.TrimSpace(row.SenderSupportEmail) != ""
}

func senderPostalAddress(row *jobRow) string {
	parts := []string{strings.TrimSpace(row.SenderStreet), strings.TrimSpace(row.SenderCity)}
	locality := strings.TrimSpace(strings.Join([]string{
		strings.TrimSpace(row.SenderRegion),
		strings.TrimSpace(row.SenderPostalCode),
	}, " "))
	if locality != "" {
		parts = append(parts, locality)
	}
	parts = append(parts, strings.TrimSpace(row.SenderCountry))
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			values = append(values, part)
		}
	}
	return strings.Join(values, ", ")
}

func (w *Worker) checkCampaignReputation(ctx context.Context, campaignID, organizationID string) error {
	var total, bounced, complained int
	if err := w.pool.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE status = 'bounced'),
		       count(*) FILTER (WHERE status = 'complained')
		FROM campaign_recipients
		WHERE organization_id = $1 AND campaign_id = $2
	`, organizationID, campaignID).Scan(&total, &bounced, &complained); err != nil {
		return fmt.Errorf("count campaign reputation events: %w", err)
	}
	if total == 0 || (float64(bounced)/float64(total) <= w.cfg.MaxBounceRate &&
		float64(complained)/float64(total) <= w.cfg.MaxComplaintRate) {
		return nil
	}

	message := fmt.Sprintf("Campaign paused automatically: bounce rate %.2f%% (limit %.2f%%), complaint rate %.3f%% (limit %.3f%%).",
		100*float64(bounced)/float64(total), 100*w.cfg.MaxBounceRate,
		100*float64(complained)/float64(total), 100*w.cfg.MaxComplaintRate)
	var pausedID string
	err := w.pool.QueryRow(ctx, `
		UPDATE campaigns SET status = 'paused', paused_at = now(), updated_at = now()
		WHERE id = $1 AND organization_id = $2 AND status IN ('processing', 'sending')
		RETURNING id
	`, campaignID, organizationID).Scan(&pausedID)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("pause campaign after reputation threshold: %w", err)
	}
	if _, err := w.pool.Exec(ctx, `
		INSERT INTO campaign_alerts (organization_id, campaign_id, alert_type, message)
		VALUES ($1, $2, 'reputation_pause', $3)
	`, organizationID, campaignID, message); err != nil {
		return fmt.Errorf("create campaign reputation alert: %w", err)
	}
	w.logger.Warn("campaign paused after reputation threshold", "campaign_id", campaignID, "message", message)
	return nil
}

// acquireDomainSlot reserves a concurrency slot for the given domain.
func (w *Worker) acquireDomainSlot(domain string) bool {
	if domain == "" {
		return true
	}
	w.domainMu.Lock()
	defer w.domainMu.Unlock()
	limit := w.cfg.DomainConcurrencyLimit
	if w.domainInFlight[domain] >= limit {
		return false
	}
	w.domainInFlight[domain]++
	return true
}

// releaseDomainSlot frees a concurrency slot for the given domain.
func (w *Worker) releaseDomainSlot(domain string) {
	if domain == "" {
		return
	}
	w.domainMu.Lock()
	defer w.domainMu.Unlock()
	if w.domainInFlight[domain] > 0 {
		w.domainInFlight[domain]--
	}
}

func (w *Worker) cancelPendingJob(ctx context.Context, row *jobRow, reason string) error {
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := w.releaseCampaignQuotaTx(ctx, tx, row); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'cancelled', last_error = $2,
		    failure_started_at = NULL, processing_started_at = NULL,
		    nats_publish_claimed_at = NULL, nats_published_at = NULL,
		    updated_at = now()
		WHERE id = $1 AND status IN ('queued', 'processing', 'deferred')
	`, row.ID, reason); err != nil {
		return fmt.Errorf("cancel job: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipients
		SET status = 'skipped'
		WHERE campaign_id = $1 AND contact_id = $2 AND status = 'pending'
	`, row.CampaignID, row.ContactID); err != nil {
		return fmt.Errorf("skip recipient: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit cancellation: %w", err)
	}

	observability.DeliveryJobs.WithLabelValues("cancelled").Inc()
	w.maybeCompleteCampaign(ctx, row.CampaignID, row.OrganizationID)
	return nil
}

func (w *Worker) expireCampaignDeadlines(ctx context.Context, campaignID string) (int, error) {
	rows, err := w.pool.Query(ctx, `
		WITH candidates AS (
			SELECT id, organization_id
			FROM campaigns
			WHERE status IN ('sending', 'paused')
			  AND delivery_deadline_at <= now()
			  AND deadline_cancelled_at IS NULL
			  AND (
			      deadline_cancel_attempted_at IS NULL
			      OR deadline_cancel_attempted_at < now() - interval '5 minutes'
			  )
			  AND ($1::text = '' OR id::text = $1)
			ORDER BY delivery_deadline_at, id
			LIMIT 25
			FOR UPDATE SKIP LOCKED
		)
		UPDATE campaigns c
		SET status = 'paused', deadline_cancel_attempted_at = now(), updated_at = now()
		FROM candidates
		WHERE c.id = candidates.id
		RETURNING c.id::text, c.organization_id::text
	`, campaignID)
	if err != nil {
		return 0, fmt.Errorf("claim campaigns past delivery deadline: %w", err)
	}
	type expiredCampaign struct {
		id             string
		organizationID string
	}
	var expired []expiredCampaign
	for rows.Next() {
		var item expiredCampaign
		if err := rows.Scan(&item.id, &item.organizationID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan campaign past delivery deadline: %w", err)
		}
		expired = append(expired, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read campaigns past delivery deadline: %w", err)
	}

	cancelledTotal := 0
	var firstErr error
	for _, item := range expired {
		if w.cfg.CampaignTransport == "kumomta" {
			canceller, ok := w.transport.(delivery.CampaignQueueCanceller)
			if !ok {
				err := errors.New("KumoMTA campaign queue cancellation is not configured")
				w.logger.Error("cancel expired KumoMTA campaign queue",
					"campaign_id", item.id, "error", err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			cancelCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := canceller.CancelCampaign(cancelCtx, item.id)
			cancel()
			if err != nil {
				w.logger.Error("cancel expired KumoMTA campaign queue",
					"campaign_id", item.id, "error", err)
				if firstErr == nil {
					firstErr = fmt.Errorf("cancel KumoMTA campaign %s: %w", item.id, err)
				}
				continue
			}
		}

		tx, err := w.pool.Begin(ctx)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("begin campaign deadline finalization: %w", err)
			}
			continue
		}
		var stillExpired bool
		err = tx.QueryRow(ctx, `
			SELECT status = 'paused' AND delivery_deadline_at <= now()
			       AND deadline_cancelled_at IS NULL
			FROM campaigns
			WHERE id = $1::uuid AND organization_id = $2::uuid
			FOR UPDATE
		`, item.id, item.organizationID).Scan(&stillExpired)
		if err != nil {
			_ = tx.Rollback(ctx)
			if firstErr == nil {
				firstErr = fmt.Errorf("lock campaign deadline finalization: %w", err)
			}
			continue
		}
		if !stillExpired {
			if err := tx.Commit(ctx); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("commit skipped campaign deadline: %w", err)
			}
			continue
		}

		var cancelled int
		err = tx.QueryRow(ctx, `
			WITH cancelled AS (
				UPDATE delivery_jobs dj
				SET status = 'cancelled', last_error = 'deadline',
				    failure_started_at = NULL, processing_started_at = NULL,
				    nats_publish_claimed_at = NULL, nats_published_at = NULL,
				    updated_at = now()
				WHERE dj.campaign_id = $1::uuid
				  AND dj.organization_id = $2::uuid
				  AND dj.status IN ('queued', 'processing', 'submitted', 'deferred')
				  AND NOT EXISTS (
				      SELECT 1 FROM delivery_journey_events e
				      WHERE e.delivery_job_id = dj.id
				        AND e.event_type IN (
				            'accepted_by_recipient_server', 'bounced', 'complained',
				            'unsubscribed'
				        )
				  )
				  AND NOT EXISTS (
				      SELECT 1 FROM message_events e
				      WHERE e.delivery_job_id = dj.id
				        AND e.event_type IN (
				            'delivered', 'bounced', 'complained', 'unsubscribed'
				        )
				  )
				RETURNING dj.id, dj.organization_id, dj.campaign_id, dj.contact_id
			), recipients AS (
				UPDATE campaign_recipients cr
				SET status = 'skipped'
				FROM cancelled
				WHERE cr.campaign_id = cancelled.campaign_id
				  AND cr.organization_id = cancelled.organization_id
				  AND cr.contact_id = cancelled.contact_id
				  AND cr.status IN ('pending', 'submitted')
				RETURNING cr.id, cr.organization_id, cr.campaign_id, cr.contact_id
			), recipient_tracking AS (
				UPDATE campaign_recipient_tracking crt
				SET delivery_status = 'cancelled', failed_at = NULL,
				    journey_status = 'expired', journey_reason = 'deadline',
				    journey_last_event_at = now(), journey_next_retry_at = NULL,
				    updated_at = now()
				FROM cancelled
				WHERE crt.delivery_job_id = cancelled.id
				  AND crt.organization_id = cancelled.organization_id
				RETURNING crt.id, crt.organization_id, crt.campaign_id, crt.recipient_id,
				          crt.contact_id, crt.delivery_job_id, crt.tracking_id
			), journey_events AS (
				INSERT INTO delivery_journey_events (
					organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
					event_type, source, source_event_id, event_timestamp, reason,
					event_metadata, event_hash
				)
				SELECT organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				       'expired', 'sendwise', 'deadline:' || delivery_job_id::text, now(),
				       'deadline', '{"reason":"deadline"}'::jsonb,
				       md5(organization_id::text || ':' || delivery_job_id::text || ':journey:deadline')
				FROM recipient_tracking
				ON CONFLICT (organization_id, event_hash) DO NOTHING
				RETURNING id
			), message_events_inserted AS (
				INSERT INTO message_events (
					organization_id, campaign_id, contact_id, delivery_job_id, event_type, metadata
				)
				SELECT organization_id, campaign_id, contact_id, id, 'expired',
				       '{"reason":"deadline"}'::jsonb
				FROM cancelled
				RETURNING id
			), tracking_events AS (
				INSERT INTO email_tracking_events (
					organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
					tracking_id, event_type, event_metadata, event_hash
				)
				SELECT organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				       tracking_id, 'expired', '{"reason":"deadline"}'::jsonb,
				       md5(delivery_job_id::text || ':deadline-cancelled')
				FROM recipient_tracking
				ON CONFLICT DO NOTHING
				RETURNING id
			), finalized AS (
				UPDATE campaigns
				SET status = 'completed', completed_at = now(), deadline_cancelled_at = now(),
				    updated_at = now()
				WHERE id = $1::uuid AND organization_id = $2::uuid
				RETURNING id
			)
			SELECT count(*)::int FROM cancelled
		`, item.id, item.organizationID).Scan(&cancelled)
		if err == nil {
			err = tx.Commit(ctx)
		} else {
			_ = tx.Rollback(ctx)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("finalize campaign delivery deadline: %w", err)
			}
			continue
		}
		cancelledTotal += cancelled
		w.logger.Info("campaign delivery deadline reached",
			"campaign_id", item.id, "cancelled_jobs", cancelled)
	}
	return cancelledTotal, firstErr
}

func (w *Worker) maybeCompleteCampaign(ctx context.Context, campaignID, organizationID string) {
	if _, err := w.pool.Exec(ctx, `
		UPDATE campaigns c
		SET status = 'completed', completed_at = now(), updated_at = now()
		WHERE c.id = $1 AND c.organization_id = $2 AND c.status = 'sending'
		  AND NOT EXISTS (
			  SELECT 1
			  FROM delivery_jobs dj
			  LEFT JOIN campaign_recipient_tracking crt
			    ON crt.delivery_job_id = dj.id AND crt.organization_id = dj.organization_id
			  WHERE dj.campaign_id = c.id AND dj.organization_id = c.organization_id
			    AND (
			        dj.status IN ('queued', 'processing', 'deferred')
			        OR (
			            $3::boolean
			            AND dj.status = 'submitted'
			            AND COALESCE(crt.journey_status, '') NOT IN (
			                'accepted_by_recipient_server', 'bounced', 'complained',
			                'unsubscribed', 'expired', 'failed'
			            )
			        )
			    )
		  )
	`, campaignID, organizationID, w.cfg.CampaignTransport == "kumomta"); err != nil {
		w.logger.Warn("complete campaign", "campaign_id", campaignID, "error", err)
	}
}

func (w *Worker) schedulerLoop(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.SchedulerInterval)
	defer ticker.Stop()
	diskTicker := time.NewTicker(time.Hour)
	defer diskTicker.Stop()
	reconcileInterval := w.cfg.DeliveryJourneyReconcileInterval
	if reconcileInterval <= 0 {
		reconcileInterval = time.Minute
	}
	journeyTicker := time.NewTicker(reconcileInterval)
	defer journeyTicker.Stop()
	egressInterval := w.cfg.DeliveryEgressCheckInterval
	if egressInterval <= 0 {
		egressInterval = 15 * time.Minute
	}
	egressTicker := time.NewTicker(egressInterval)
	defer egressTicker.Stop()

	w.refreshDeliveryEgressHealthMetrics(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-diskTicker.C:
			w.warnIfDiskSpaceLow()
		case <-egressTicker.C:
			w.refreshDeliveryEgressHealthMetrics(ctx)
		case <-journeyTicker.C:
			w.reconcileDeliveryJourneys(ctx)
		case <-ticker.C:
			observability.QueuePolls.Inc()
			if _, err := w.expireCampaignDeadlines(ctx, ""); err != nil {
				w.logger.Error("expire campaigns past delivery deadline", "error", err)
			}
			resumed, err := w.campaigns.RepublishPendingWithStaleTimeout(ctx, 1000, w.cfg.NATSStalePublishTimeout)
			if err != nil {
				w.logger.Error("resume deferred delivery jobs", "error", err)
			} else if resumed > 0 {
				w.logger.Info("resumed due delivery jobs", "jobs", resumed)
			}
			if w.cfg.CampaignTransport != "kumomta" {
				if blocked, reason := w.deliveryEgressBlocked(ctx); blocked {
					w.logger.Warn("skipping due campaign queueing because outbound SMTP egress is blocked", "reason", reason)
					continue
				}
			}
			refs, err := w.campaigns.DueCampaigns(ctx, 25)
			if err != nil {
				w.logger.Error("claim due campaigns", "error", err)
				continue
			}
			for _, ref := range refs {
				count, err := w.campaigns.Queue(ctx, ref.ID, ref.OrganizationID)
				if err != nil {
					w.logger.Error("queue campaign",
						"campaign_id", ref.ID,
						"organization_id", ref.OrganizationID,
						"error", err,
					)
					continue
				}
				w.logger.Info("campaign queued", "campaign_id", ref.ID, "jobs", count)
			}
		}
	}
}

func (w *Worker) reconcileDeliveryJourneys(ctx context.Context) {
	if w.cfg.CampaignTransport == "kumomta" {
		candidates, err := delivery.CountReapableKumoSubmissions(
			ctx, w.pool, w.cfg.KumoInflightTimeout, 1000,
		)
		if err != nil {
			w.logger.Warn("count reapable KumoMTA submissions", "error", err)
			return
		}
		requeued, err := delivery.ReapStuckKumoSubmissions(
			ctx, w.pool, w.cfg.KumoInflightTimeout, 1000, 1000,
		)
		if err != nil {
			w.logger.Warn("reap stuck KumoMTA submissions", "error", err)
			return
		}
		if w.shouldLogKumoReaper(time.Now()) {
			w.logger.Info(fmt.Sprintf("kumomta reaper: candidates=%d requeued=%d", candidates, requeued))
		}
		observability.DeliveryJourneyStuckMessages.Set(0)
		return
	}

	if w.journeyReconciler != nil {
		if _, err := w.journeyReconciler.ReconcileBatch(
			ctx, w.cfg.DeliveryJourneyReconcileBatch, w.cfg.DeliveryJourneyStuckAfter,
		); err != nil {
			w.logger.Warn("reconcile Stalwart delivery journeys", "error", err)
		}
	}

	var stuck int64
	if err := w.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM campaign_recipient_tracking crt
		JOIN delivery_jobs dj
		  ON dj.organization_id = crt.organization_id
		 AND dj.id = crt.delivery_job_id
		WHERE dj.status IN ('submitted', 'accepted')
		  AND crt.journey_status IN ('submitted_to_mail_server', 'relaying')
		  AND COALESCE(crt.journey_last_stalwart_event_at, crt.accepted_at, dj.updated_at)
		      <= now() - $1::interval
	`, fmt.Sprintf("%f seconds", w.cfg.DeliveryJourneyStuckAfter.Seconds())).Scan(&stuck); err != nil {
		w.logger.Warn("count stuck delivery journeys", "error", err)
		return
	}
	observability.DeliveryJourneyStuckMessages.Set(float64(stuck))
	if stuck > 0 {
		w.logger.Warn("Stalwart delivery journeys are stuck without recent outbound events", "count", stuck)
	}
}

func (w *Worker) shouldLogKumoReaper(now time.Time) bool {
	w.reaperLogMu.Lock()
	defer w.reaperLogMu.Unlock()
	if !w.lastKumoReaperLog.IsZero() && now.Sub(w.lastKumoReaperLog) < time.Hour {
		return false
	}
	w.lastKumoReaperLog = now
	return true
}

func (w *Worker) RefreshDeliveryEgressHealthMetricsForTest(ctx context.Context) {
	w.refreshDeliveryEgressHealthMetrics(ctx)
}

func (w *Worker) refreshDeliveryEgressHealthMetrics(ctx context.Context) {
	if w.cfg.CampaignTransport == "kumomta" {
		w.refreshKumoEgressTargetMetrics(ctx)
		return
	}
	var status, ipv4Status, ipv6Status string
	var checkedAt time.Time
	var ipv4CheckedAt, ipv6CheckedAt *time.Time
	err := w.pool.QueryRow(ctx, `
		SELECT status, checked_at, ipv4_status, ipv4_checked_at, ipv6_status, ipv6_checked_at
		FROM delivery_egress_health
		WHERE id = 1::smallint
	`).Scan(&status, &checkedAt, &ipv4Status, &ipv4CheckedAt, &ipv6Status, &ipv6CheckedAt)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			w.logger.Warn("read delivery egress health for metrics", "error", err)
		}
		return
	}
	interval := w.cfg.DeliveryEgressCheckInterval
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	if status == "blocked" && time.Since(checkedAt) <= 3*interval {
		observability.DeliveryEgressBlocked.Set(1)
	} else {
		observability.DeliveryEgressBlocked.Set(0)
	}
	observability.DeliveryEgressLastCheckTimestamp.Set(float64(checkedAt.Unix()))
	for _, family := range []struct {
		name      string
		status    string
		checkedAt *time.Time
	}{
		{name: "ipv4", status: ipv4Status, checkedAt: ipv4CheckedAt},
		{name: "ipv6", status: ipv6Status, checkedAt: ipv6CheckedAt},
	} {
		familyFresh := family.checkedAt != nil && time.Since(*family.checkedAt) <= 3*interval
		if family.status == "blocked" && familyFresh {
			observability.DeliveryEgressFamilyBlocked.WithLabelValues(family.name).Set(1)
		} else {
			observability.DeliveryEgressFamilyBlocked.WithLabelValues(family.name).Set(0)
		}
		lastCheck := float64(0)
		if family.checkedAt != nil {
			lastCheck = float64(family.checkedAt.Unix())
		}
		observability.DeliveryEgressFamilyLastCheckTimestamp.WithLabelValues(family.name).Set(lastCheck)
	}
}

func (w *Worker) refreshKumoEgressTargetMetrics(ctx context.Context) {
	interval := w.cfg.DeliveryEgressCheckInterval
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	now := time.Now()
	for _, target := range []string{"gmail", "yahoo", "outlook", "generic"} {
		observability.DeliveryEgressTargetBlocked.WithLabelValues(target).Set(0)
		observability.DeliveryEgressTargetLastCheckTimestamp.WithLabelValues(target).Set(0)
	}
	expectedFamily := "ipv4"
	if w.cfg.KumoPreferIPv6 && strings.TrimSpace(w.cfg.KumoEgressIPv6Source) != "" {
		expectedFamily = "ipv6"
	}
	rows, err := w.pool.Query(ctx, `
		SELECT target, status, checked_at, probe_family
		FROM delivery_egress_targets
		WHERE target IN ('gmail', 'yahoo', 'outlook', 'generic')
	`)
	if err != nil {
		w.logger.Warn("read KumoMTA egress target health for metrics", "error", err)
		return
	}
	defer rows.Close()
	blockedTargets := 0
	for rows.Next() {
		var target, status, probeFamily string
		var checkedAt time.Time
		if err := rows.Scan(&target, &status, &checkedAt, &probeFamily); err != nil {
			w.logger.Warn("scan KumoMTA egress target health for metrics", "error", err)
			return
		}
		fresh := now.Sub(checkedAt) <= 3*interval
		blocked := fresh && status == "blocked" && probeFamily == expectedFamily
		if blocked {
			blockedTargets++
		}
		observability.DeliveryEgressTargetBlocked.WithLabelValues(target).Set(boolGauge(blocked))
		observability.DeliveryEgressTargetLastCheckTimestamp.WithLabelValues(target).Set(float64(checkedAt.Unix()))
	}
	if err := rows.Err(); err != nil {
		w.logger.Warn("iterate KumoMTA egress target health for metrics", "error", err)
		return
	}
	observability.DeliveryEgressBlocked.Set(boolGauge(blockedTargets == 4))
}

func (w *Worker) DeliveryEgressGateBlocked(ctx context.Context) (bool, string) {
	return w.deliveryEgressBlocked(ctx)
}

func (w *Worker) deliveryEgressBlocked(ctx context.Context) (bool, string) {
	if !w.cfg.DeliveryEgressGateEnabled {
		return false, ""
	}
	if w.cfg.CampaignTransport == "kumomta" {
		var count, blocked int
		expectedFamily := "ipv4"
		if w.cfg.KumoPreferIPv6 && strings.TrimSpace(w.cfg.KumoEgressIPv6Source) != "" {
			expectedFamily = "ipv6"
		}
		err := w.pool.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (WHERE status = 'blocked')
			FROM delivery_egress_targets
			WHERE target IN ('gmail', 'yahoo', 'outlook', 'generic')
			  AND checked_at >= now() - $1::interval
			  AND probe_family = $2::text
		`, fmt.Sprintf("%f seconds", 3*defaultEgressInterval(w.cfg.DeliveryEgressCheckInterval).Seconds()), expectedFamily).
			Scan(&count, &blocked)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				w.logger.Warn("read KumoMTA egress target health", "error", err)
			}
			return false, ""
		}
		return count == 4 && blocked == 4, "all recipient provider egress targets are blocked"
	}
	var status, detail, ipv4Status, ipv4Detail string
	var checkedAt time.Time
	var ipv4CheckedAt *time.Time
	err := w.pool.QueryRow(ctx, `
		SELECT status, COALESCE(detail, ''), checked_at,
		       ipv4_status, COALESCE(ipv4_detail, ''), ipv4_checked_at
		FROM delivery_egress_health
		WHERE id = 1::smallint
	`).Scan(&status, &detail, &checkedAt, &ipv4Status, &ipv4Detail, &ipv4CheckedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, ""
		}
		w.logger.Warn("read delivery egress health", "error", err)
		return false, ""
	}
	interval := defaultEgressInterval(w.cfg.DeliveryEgressCheckInterval)
	if time.Since(checkedAt) > 3*interval {
		return false, ""
	}
	return egressStatusBlocks(w.cfg.CampaignTransport, status, ipv4Status), detail
}

func (w *Worker) deliveryEgressBlockedForRecipient(ctx context.Context, email string) (bool, string) {
	if !w.cfg.DeliveryEgressGateEnabled {
		return false, ""
	}
	if w.cfg.CampaignTransport != "kumomta" {
		return w.deliveryEgressBlocked(ctx)
	}
	target := egressTargetForEmail(email)
	expectedFamily := "ipv4"
	if w.cfg.KumoPreferIPv6 && strings.TrimSpace(w.cfg.KumoEgressIPv6Source) != "" {
		expectedFamily = "ipv6"
	}
	var status, detail string
	var checkedAt time.Time
	err := w.pool.QueryRow(ctx, `
		SELECT status, COALESCE(detail, ''), checked_at
		FROM delivery_egress_targets
		WHERE target = $1::text AND probe_family = $2::text
	`, target, expectedFamily).Scan(&status, &detail, &checkedAt)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			w.logger.Warn("read recipient-provider egress health", "target", target, "error", err)
		}
		return false, ""
	}
	if !egressTargetIsFreshAndBlocked(status, checkedAt, time.Now(), w.cfg.DeliveryEgressCheckInterval) {
		return false, ""
	}
	return true, detail
}

func egressTargetForEmail(email string) string {
	domain := strings.ToLower(strings.TrimSuffix(domainOf(email), "."))
	switch {
	case domainMatchesProvider(domain, "gmail.com", "googlemail.com"):
		return "gmail"
	case domainMatchesProvider(domain, "yahoo.com", "yahoo.co.uk", "yahoo.co.jp", "yahoo.fr", "yahoo.de",
		"ymail.com", "rocketmail.com", "aol.com", "aim.com") ||
		domainHasBrandPrefix(domain, "yahoo.", "ymail.", "rocketmail."):
		return "yahoo"
	case domainMatchesProvider(domain, "outlook.com", "outlook.co.uk", "outlook.fr",
		"hotmail.com", "hotmail.co.uk", "hotmail.fr", "live.com", "live.co.uk", "msn.com") ||
		domainHasBrandPrefix(domain, "outlook.", "hotmail.", "live."):
		return "outlook"
	default:
		return "generic"
	}
}

func domainHasBrandPrefix(domain string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(domain, prefix) {
			return true
		}
	}
	return false
}

func domainMatchesProvider(domain string, suffixes ...string) bool {
	for _, suffix := range suffixes {
		if domain == suffix || strings.HasSuffix(domain, "."+suffix) {
			return true
		}
	}
	return false
}

func egressTargetIsFreshAndBlocked(status string, checkedAt, now time.Time, interval time.Duration) bool {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	return status == "blocked" && now.Sub(checkedAt) <= 3*interval
}

func defaultEgressInterval(interval time.Duration) time.Duration {
	if interval <= 0 {
		return 15 * time.Minute
	}
	return interval
}

func boolGauge(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func egressStatusBlocks(campaignTransport, aggregateStatus, ipv4Status string) bool {
	if campaignTransport == "kumomta" {
		return ipv4Status == "blocked"
	}
	return aggregateStatus == "blocked"
}

func personalizationData(row *jobRow, unsubscribeURL string) map[string]string {
	data := map[string]string{
		"first_name":      row.FirstName,
		"last_name":       row.LastName,
		"email":           row.Email,
		"organization":    row.Organization,
		"unsubscribe_url": unsubscribeURL,
	}

	var custom map[string]any
	if err := json.Unmarshal(row.CustomFields, &custom); err == nil {
		for key, value := range custom {
			text := fmt.Sprint(value)
			data["custom."+key] = text
			if _, exists := data[key]; !exists {
				data[key] = text
			}
		}
	}
	return data
}

func appendBeforeBodyClose(document, fragment string) string {
	if marker := strings.Index(document, `data-sendwise-compliance-footer="true"`); marker >= 0 {
		if start := strings.LastIndex(document[:marker], "<"); start >= 0 {
			return document[:start] + fragment + document[start:]
		}
	}
	if idx := strings.LastIndex(strings.ToLower(document), "</body>"); idx >= 0 {
		return document[:idx] + fragment + document[idx:]
	}
	return document + fragment
}

func isTerminalJobStatus(status string) bool {
	switch status {
	case "submitted", "accepted", "bounced", "complained", "unsubscribed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt >= 10 {
		return 6 * time.Hour
	}
	delay := time.Duration(1<<uint(attempt-1)) * time.Minute
	if delay > 6*time.Hour {
		return 6 * time.Hour
	}
	return delay
}

func truncateError(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) > 1000 {
		return message[:1000]
	}
	return message
}

func domainOf(email string) string {
	if idx := strings.LastIndex(email, "@"); idx >= 0 {
		return email[idx+1:]
	}
	return ""
}
