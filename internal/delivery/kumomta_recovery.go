package delivery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const stuckKumoSubmissionPredicate = `
	FROM delivery_jobs dj
	JOIN campaigns campaign
	  ON campaign.id = dj.campaign_id
	 AND campaign.organization_id = dj.organization_id
	JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
	JOIN contacts c ON c.id = dj.contact_id
	WHERE dj.status = ANY($4::text[])
	  AND ledger.state = 'in_flight'
	  AND ledger.updated_at <= now() - $2::interval
	  AND campaign.status IN ('sending', 'completed')
	  AND (campaign.delivery_deadline_at IS NULL OR campaign.delivery_deadline_at > now())
	  AND campaign.deadline_cancelled_at IS NULL
	  AND ($1::uuid IS NULL OR dj.campaign_id = $1::uuid)
	  AND (
	      dj.status <> 'processing'
	      OR dj.processing_started_at IS NULL
	      OR dj.processing_started_at <= now() - $2::interval
	  )
	  AND c.status = 'subscribed'
	  AND NOT EXISTS (
	      SELECT 1 FROM suppressions s
	      WHERE s.organization_id = dj.organization_id
	        AND lower(s.email) = lower(c.email)
	  )
	  AND NOT EXISTS (
	      SELECT 1 FROM delivery_journey_events e
	      WHERE e.delivery_job_id = dj.id
	        AND (
	            e.source = 'kumomta_webhook'
	            OR e.event_type IN ('bounced', 'complained', 'opened', 'clicked', 'unsubscribed')
	        )
	  )
	  -- Worker-written accepted/delivered bookkeeping is not proof of provider acceptance.
	  AND NOT EXISTS (
	      SELECT 1 FROM message_events e
	      WHERE e.delivery_job_id = dj.id
	        AND e.event_type IN ('bounced', 'complained', 'opened', 'clicked', 'unsubscribed')
	  )
	  AND NOT EXISTS (
	      SELECT 1 FROM email_tracking_events e
	      WHERE e.delivery_job_id = dj.id
	        AND e.event_type IN ('bounced', 'complained', 'opened', 'clicked', 'unsubscribed')
	  )
`

func CountStuckKumoSubmissions(
	ctx context.Context,
	pool *pgxpool.Pool,
	campaignID string,
	timeout time.Duration,
	limit int,
) (int, error) {
	if err := validateKumoRecovery(timeout, limit, 1); err != nil {
		return 0, err
	}
	return countStuckKumoSubmissions(ctx, pool, campaignID, timeout, limit, []string{"submitted"})
}

func CountReapableKumoSubmissions(
	ctx context.Context,
	pool *pgxpool.Pool,
	timeout time.Duration,
	limit int,
) (int, error) {
	if err := validateKumoRecovery(timeout, limit, 1); err != nil {
		return 0, err
	}
	return countStuckKumoSubmissions(ctx, pool, "", timeout, limit,
		[]string{"submitted", "queued", "deferred", "processing"})
}

func countStuckKumoSubmissions(
	ctx context.Context,
	pool *pgxpool.Pool,
	campaignID string,
	timeout time.Duration,
	limit int,
	statuses []string,
) (int, error) {
	var campaignArg any
	if campaignID != "" {
		parsed, err := uuid.Parse(campaignID)
		if err != nil {
			return 0, fmt.Errorf("parse campaign ID: %w", err)
		}
		campaignArg = parsed
	}
	var count int
	err := pool.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT dj.id
	`+stuckKumoSubmissionPredicate+`
			ORDER BY ledger.updated_at, dj.id
			LIMIT $3::integer
		) eligible
	`, campaignArg, intervalString(timeout), limit, statuses).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count stuck KumoMTA submissions: %w", err)
	}
	return count, nil
}

func RequeueStuckKumoSubmissions(
	ctx context.Context,
	pool *pgxpool.Pool,
	campaignID string,
	timeout time.Duration,
	limit int,
	perDay int,
) (int, error) {
	if err := validateKumoRecovery(timeout, limit, perDay); err != nil {
		return 0, err
	}
	return requeueStuckKumoSubmissions(ctx, pool, campaignID, timeout, limit, perDay, []string{"submitted"})
}

func ReapStuckKumoSubmissions(
	ctx context.Context,
	pool *pgxpool.Pool,
	timeout time.Duration,
	limit int,
	perDay int,
) (int, error) {
	if err := validateKumoRecovery(timeout, limit, perDay); err != nil {
		return 0, err
	}
	return requeueStuckKumoSubmissions(ctx, pool, "", timeout, limit, perDay,
		[]string{"submitted", "queued", "deferred", "processing"})
}

func requeueStuckKumoSubmissions(
	ctx context.Context,
	pool *pgxpool.Pool,
	campaignID string,
	timeout time.Duration,
	limit int,
	perDay int,
	statuses []string,
) (int, error) {
	var campaignArg any
	if campaignID != "" {
		parsed, err := uuid.Parse(campaignID)
		if err != nil {
			return 0, fmt.Errorf("parse campaign ID: %w", err)
		}
		campaignArg = parsed
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin KumoMTA requeue: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(730048)`); err != nil {
		return 0, fmt.Errorf("lock KumoMTA recovery schedule: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT dj.id
	`+stuckKumoSubmissionPredicate+`
		ORDER BY ledger.updated_at, dj.id
		LIMIT $3::integer
		FOR UPDATE OF dj, ledger SKIP LOCKED
	`, campaignArg, intervalString(timeout), limit, statuses)
	if err != nil {
		return 0, fmt.Errorf("select stuck KumoMTA submissions: %w", err)
	}
	var jobIDs []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan stuck KumoMTA submission: %w", err)
		}
		jobIDs = append(jobIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("read stuck KumoMTA submissions: %w", err)
	}
	rows.Close()
	if len(jobIDs) == 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, fmt.Errorf("commit empty KumoMTA requeue: %w", err)
		}
		return 0, nil
	}

	var requeued int
	err = tx.QueryRow(ctx, `
		WITH selected AS (
			SELECT dj.id,
			       row_number() OVER (ORDER BY ledger.updated_at, dj.id) - 1 AS ordinal,
			       (
			           SELECT count(*)::bigint
			           FROM kumomta_submission_ledger
			           WHERE recovery_due_at >= now() - interval '24 hours'
			       ) AS pending_count
		`+stuckKumoSubmissionPredicate+`
			  AND dj.id = ANY($5::uuid[])
			  AND $3::integer > 0
		), reset_ledger AS (
			UPDATE kumomta_submission_ledger ledger
			SET state = 'retryable',
			    recovery_scheduled_at = now(),
			    recovery_due_at = now()
			        + floor((selected.pending_count + selected.ordinal) / $6::numeric)::integer
			          * interval '1 day',
			    updated_at = now()
			FROM selected
			WHERE ledger.delivery_job_id = selected.id
			  AND ledger.state = 'in_flight'
			RETURNING ledger.delivery_job_id, ledger.recovery_due_at
		), consumed_reservations AS (
			UPDATE kumomta_daily_volume_reservations reservation
			SET state = 'consumed', updated_at = now()
			FROM reset_ledger
			WHERE reservation.delivery_job_id = reset_ledger.delivery_job_id
			  AND reservation.state = 'reserved'
			RETURNING reservation.sending_date
		), consumed_volume AS (
			UPDATE kumomta_daily_volume volume
			SET reserved = GREATEST(0, volume.reserved - counts.consumed_count),
			    consumed = volume.consumed + counts.consumed_count
			FROM (
				SELECT sending_date, count(*)::integer AS consumed_count
				FROM consumed_reservations
				GROUP BY sending_date
			) counts
			WHERE volume.sending_date = counts.sending_date
			RETURNING volume.sending_date
		), requeued_jobs AS (
		UPDATE delivery_jobs dj
		SET status = 'queued',
		    next_attempt_at = reset_ledger.recovery_due_at,
		    accepted_at = NULL,
		    processing_started_at = NULL,
		    nats_publish_claimed_at = NULL,
		    nats_published_at = NULL,
		    last_error = 'KumoMTA submission recovery',
		    updated_at = now()
		FROM selected
		JOIN reset_ledger ON reset_ledger.delivery_job_id = selected.id
		CROSS JOIN (SELECT count(*) FROM consumed_volume) AS volume_consumption
		WHERE dj.id = selected.id
		RETURNING dj.id, dj.campaign_id, dj.organization_id
		), reopened_campaigns AS (
			UPDATE campaigns campaign
			SET status = 'sending', completed_at = NULL, updated_at = now()
			FROM (SELECT DISTINCT campaign_id, organization_id FROM requeued_jobs) jobs
			WHERE campaign.id = jobs.campaign_id
			  AND campaign.organization_id = jobs.organization_id
			  AND campaign.status = 'completed'
			RETURNING campaign.id
		)
		SELECT count(*)::int FROM requeued_jobs
	`, campaignArg, intervalString(timeout), limit, statuses, jobIDs, perDay).Scan(&requeued)
	if err != nil {
		return 0, fmt.Errorf("reset stuck KumoMTA submissions: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit KumoMTA requeue: %w", err)
	}
	return requeued, nil
}

func validateKumoRecovery(timeout time.Duration, limit, perDay int) error {
	if timeout <= 0 {
		return errors.New("KumoMTA in-flight timeout must be positive")
	}
	if limit <= 0 {
		return errors.New("KumoMTA requeue limit must be positive")
	}
	if perDay <= 0 {
		return errors.New("KumoMTA requeue per-day limit must be positive")
	}
	return nil
}

func intervalString(duration time.Duration) string {
	return fmt.Sprintf("%f seconds", duration.Seconds())
}
