package api

import (
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/khayode/email-platform/internal/httpx"
)

func (s *Server) resendUndeliveredCampaign(w http.ResponseWriter, r *http.Request) {
	sourceID := r.PathValue("id")
	if _, err := uuid.Parse(sourceID); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_campaign_id", "The campaign ID is invalid.")
		return
	}
	organizationID := s.organizationID(r)
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.logger.Error("begin undelivered campaign resend", "error", err, "campaign_id", sourceID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not create an undelivered resend.")
		return
	}
	defer tx.Rollback(r.Context())

	var resendID string
	err = tx.QueryRow(r.Context(), `
			INSERT INTO campaigns (
				organization_id, created_by, name, subject, preview_text, sender_name,
				sender_email, sender_identity_id, reply_to, list_id, segment_id, template_id,
				content, status, track_opens, track_clicks, sender_postal_address,
				delivery_deadline_hours
			)
			SELECT organization_id, created_by, left(name || ' (undelivered resend)', 255),
			       subject, preview_text, sender_name, sender_email, sender_identity_id,
			       reply_to, list_id, segment_id, template_id, content, 'processing'::text,
			       track_opens, track_clicks, sender_postal_address, delivery_deadline_hours
			FROM campaigns
			WHERE id = $1::uuid AND organization_id = $2::uuid
			RETURNING id::text
		`, sourceID, organizationID).Scan(&resendID)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("create undelivered resend campaign", "error", err, "campaign_id", sourceID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not create an undelivered resend.")
		return
	}
	tag, err := tx.Exec(r.Context(), `
			INSERT INTO campaign_recipients (organization_id, campaign_id, contact_id, email, status)
			SELECT source.organization_id, $3::uuid, source.contact_id, contact.email, 'pending'::text
			FROM campaign_recipients source
			JOIN contacts contact
			  ON contact.id = source.contact_id
			 AND contact.organization_id = source.organization_id
			 AND contact.status = 'subscribed'::text
			WHERE source.organization_id = $1::uuid
			  AND source.campaign_id = $2::uuid
			  AND NOT EXISTS (
			      SELECT 1 FROM suppressions sup
			      WHERE sup.organization_id = source.organization_id
			        AND lower(sup.email) = lower(contact.email)
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM campaign_recipient_tracking prior
			      WHERE prior.organization_id = source.organization_id
			        AND prior.campaign_id = source.campaign_id
			        AND prior.contact_id = source.contact_id
			        AND (
			            prior.delivery_status IN ('accepted'::text, 'delivered'::text, 'bounced'::text,
			                'complained'::text, 'unsubscribed'::text)
			            OR prior.open_count > 0 OR prior.click_count > 0
			        )
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM message_events event
			      WHERE event.organization_id = source.organization_id
			        AND event.campaign_id = source.campaign_id
			        AND event.contact_id = source.contact_id
			        AND event.event_type IN (
			            'accepted'::text, 'delivered'::text, 'bounced'::text, 'complained'::text,
			            'unsubscribed'::text, 'opened'::text, 'clicked'::text
			        )
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM delivery_journey_events event
			      WHERE event.organization_id = source.organization_id
			        AND event.campaign_id = source.campaign_id
			        AND event.contact_id = source.contact_id
			        AND event.event_type IN (
			            'accepted_by_recipient_server'::text, 'bounced'::text, 'complained'::text,
			            'unsubscribed'::text, 'opened'::text, 'clicked'::text
			        )
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM delivery_jobs active
			      WHERE active.organization_id = source.organization_id
			        AND active.campaign_id = source.campaign_id
			        AND active.contact_id = source.contact_id
			        AND active.status IN ('queued'::text, 'processing'::text, 'submitted'::text, 'deferred'::text)
			  )
			ON CONFLICT (campaign_id, contact_id) DO NOTHING
		`, organizationID, sourceID, resendID)
	if err != nil {
		s.logger.Error("snapshot undelivered campaign recipients", "error", err, "campaign_id", sourceID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not select undelivered recipients.")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.logger.Error("commit undelivered campaign resend", "error", err, "campaign_id", sourceID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not create an undelivered resend.")
		return
	}
	queued, err := s.campaigns.Queue(r.Context(), resendID, organizationID)
	if err != nil {
		s.logger.Error("queue undelivered campaign resend", "error", err, "campaign_id", resendID)
		_, _ = s.pool.Exec(r.Context(), `
				UPDATE campaigns SET status = 'failed'::text, updated_at = now()
				WHERE id = $1::uuid AND organization_id = $2::uuid
			`, resendID, organizationID)
		s.writeQueueError(w, err)
		return
	}
	if queued != int(tag.RowsAffected()) {
		s.logger.Error("undelivered resend recipient count changed while queueing",
			"campaign_id", resendID, "snapshot_count", tag.RowsAffected(), "queued_jobs", queued)
	}
	httpx.JSON(w, http.StatusAccepted, map[string]any{
		"campaign_id": resendID,
		"queued_jobs": queued,
	})
}

func (s *Server) retryFailedCampaignRecipients(w http.ResponseWriter, r *http.Request) {
	if s.cfg.CampaignTransport != "kumomta" {
		httpx.Error(w, http.StatusConflict, "campaign_retry_transport_unavailable", "Failed-recipient retry is available only when KumoMTA is the campaign transport.")
		return
	}
	campaignID := r.PathValue("id")
	if _, err := uuid.Parse(campaignID); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_campaign_id", "The campaign ID is invalid.")
		return
	}
	organizationID := s.organizationID(r)

	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.logger.Error("begin failed-recipient retry", "error", err, "campaign_id", campaignID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not retry failed campaign recipients.")
		return
	}
	defer tx.Rollback(r.Context())

	var campaignStatus string
	err = tx.QueryRow(r.Context(), `
		SELECT status
		FROM campaigns
		WHERE id = $1::uuid AND organization_id = $2::uuid
		FOR UPDATE
	`, campaignID, organizationID).Scan(&campaignStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("load campaign for failed-recipient retry", "error", err, "campaign_id", campaignID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not retry failed campaign recipients.")
		return
	}
	if campaignStatus != "sending" && campaignStatus != "completed" && campaignStatus != "failed" {
		httpx.Error(w, http.StatusConflict, "campaign_not_retryable", "Only sending, completed, or failed campaigns can retry recipients.")
		return
	}

	var requeued, resetLedger int64
	err = tx.QueryRow(r.Context(), `
		WITH eligible AS MATERIALIZED (
			SELECT dj.id, dj.organization_id, dj.campaign_id, dj.contact_id, cr.id AS recipient_id
			FROM delivery_jobs dj
			JOIN campaigns c
			  ON c.id = dj.campaign_id AND c.organization_id = dj.organization_id
			JOIN campaign_recipients cr
			  ON cr.campaign_id = dj.campaign_id
			 AND cr.organization_id = dj.organization_id
			 AND cr.contact_id = dj.contact_id
			 AND cr.status = 'failed'::text
			JOIN contacts ct
			  ON ct.id = dj.contact_id
			 AND ct.organization_id = dj.organization_id
			 AND ct.status = 'subscribed'::text
			JOIN kumomta_submission_ledger ledger
			  ON ledger.delivery_job_id = dj.id
			 AND ledger.state IN ('rejected'::text, 'retryable'::text)
			WHERE dj.campaign_id = $1::uuid
			  AND dj.organization_id = $2::uuid
			  AND dj.status = 'failed'::text
			  AND c.status IN ('sending'::text, 'completed'::text, 'failed'::text)
			  AND NOT EXISTS (
			      SELECT 1
			      FROM suppressions sup
			      WHERE sup.organization_id = dj.organization_id
			        AND lower(sup.email) = lower(ct.email)
			  )
			  AND NOT EXISTS (
			      SELECT 1
			      FROM message_events prior
			      WHERE prior.delivery_job_id = dj.id
			        AND prior.event_type IN (
			            'submitted'::text, 'accepted'::text, 'delivered'::text,
			            'bounced'::text, 'complained'::text, 'unsubscribed'::text,
			            'opened'::text, 'clicked'::text
			        )
			  )
			ORDER BY dj.updated_at, dj.id
			FOR UPDATE OF dj, ledger SKIP LOCKED
		),
		requeued_jobs AS (
			UPDATE delivery_jobs dj
			SET status = 'queued'::text,
			    attempts = 0,
			    failure_started_at = NULL,
			    dead_lettered_at = NULL,
			    next_attempt_at = now(),
			    nats_publish_claimed_at = NULL,
			    nats_published_at = NULL,
			    processing_started_at = NULL,
			    last_error = NULL,
			    transport_message_id = NULL,
			    accepted_at = NULL,
			    bounce_type = NULL,
			    smtp_code = NULL,
			    smtp_enhanced_code = NULL,
			    quota_reservation_id = NULL,
			    quota_deferred = false,
			    updated_at = now()
			FROM eligible
			WHERE dj.id = eligible.id
			RETURNING dj.id, dj.organization_id, dj.campaign_id, dj.contact_id
		),
		reset_ledger AS (
			UPDATE kumomta_submission_ledger ledger
			SET state = 'retryable'::text, updated_at = now()
			FROM requeued_jobs
			WHERE ledger.delivery_job_id = requeued_jobs.id
			  AND ledger.state IN ('rejected'::text, 'retryable'::text)
			RETURNING ledger.delivery_job_id
		),
		replayed_dead_letters AS (
			UPDATE dead_letter_queue dlq
			SET replayed_at = now()
			FROM requeued_jobs
			WHERE dlq.delivery_job_id = requeued_jobs.id
			  AND dlq.replayed_at IS NULL
			RETURNING dlq.delivery_job_id
		),
		reset_recipients AS (
			UPDATE campaign_recipients cr
			SET status = 'pending'::text
			FROM requeued_jobs
			WHERE cr.campaign_id = requeued_jobs.campaign_id
			  AND cr.organization_id = requeued_jobs.organization_id
			  AND cr.contact_id = requeued_jobs.contact_id
			RETURNING cr.contact_id
		),
		reset_tracking AS (
			UPDATE campaign_recipient_tracking crt
			SET delivery_status = 'queued'::text,
			    accepted_at = NULL,
			    delivered_at = NULL,
			    deferred_at = NULL,
			    bounced_at = NULL,
			    complained_at = NULL,
			    unsubscribed_at = NULL,
			    failed_at = NULL,
			    journey_status = 'queued'::text,
			    journey_last_event_at = now(),
			    journey_last_stalwart_event_at = NULL,
			    journey_last_reconciled_at = NULL,
			    journey_next_retry_at = NULL,
			    journey_remote_host = ''::text,
			    journey_smtp_code = NULL,
			    journey_enhanced_code = ''::text,
			    journey_reason = 'Manually queued after KumoMTA retry failure'::text,
			    journey_attempts = 0,
			    updated_at = now()
			FROM requeued_jobs
			WHERE crt.delivery_job_id = requeued_jobs.id
			RETURNING crt.delivery_job_id
		),
		retry_events AS (
			INSERT INTO delivery_journey_events (
				organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				event_type, source, source_event_id, event_timestamp, reason, event_metadata, event_hash
			)
			SELECT requeued_jobs.organization_id,
			       requeued_jobs.campaign_id,
			       eligible.recipient_id,
			       requeued_jobs.contact_id,
			       requeued_jobs.id,
			       'queued'::text,
			       'sendwise'::text,
			       retry.source_event_id,
			       now(),
			       'Manually queued after KumoMTA retry failure'::text,
			       jsonb_build_object('action', 'retry_failed_recipients'::text),
			       md5(retry.source_event_id)
			FROM requeued_jobs
			JOIN eligible ON eligible.id = requeued_jobs.id
			CROSS JOIN LATERAL (
				SELECT 'manual-retry:' || requeued_jobs.id::text || ':' || gen_random_uuid()::text AS source_event_id
			) retry
			ON CONFLICT (organization_id, event_hash) DO NOTHING
			RETURNING id
		)
		SELECT (SELECT count(*) FROM requeued_jobs),
		       (SELECT count(*) FROM reset_ledger)
	`, campaignID, organizationID).Scan(&requeued, &resetLedger)
	if err != nil {
		s.logger.Error("reset failed campaign recipients", "error", err, "campaign_id", campaignID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not retry failed campaign recipients.")
		return
	}
	if requeued != resetLedger {
		s.logger.Error("failed-recipient retry ledger count mismatch",
			"campaign_id", campaignID,
			"requeued_jobs", requeued,
			"reset_ledger_rows", resetLedger,
		)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not retry failed campaign recipients.")
		return
	}
	if requeued > 0 {
		if _, err := tx.Exec(r.Context(), `
			UPDATE campaigns
			SET status = 'sending'::text, completed_at = NULL, updated_at = now()
			WHERE id = $1::uuid AND organization_id = $2::uuid
			  AND status IN ('sending'::text, 'completed'::text, 'failed'::text)
		`, campaignID, organizationID); err != nil {
			s.logger.Error("resume campaign for failed-recipient retry", "error", err, "campaign_id", campaignID)
			httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not retry failed campaign recipients.")
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.logger.Error("commit failed-recipient retry", "error", err, "campaign_id", campaignID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not retry failed campaign recipients.")
		return
	}

	s.logger.Info("requeued failed KumoMTA campaign recipients",
		"campaign_id", campaignID,
		"organization_id", organizationID,
		"jobs", requeued,
	)
	httpx.JSON(w, http.StatusOK, map[string]int64{"retried": requeued})
}
