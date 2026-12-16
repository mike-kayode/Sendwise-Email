package delivery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khayode/email-platform/internal/testutil"
)

func TestRequeueStuckKumoSubmissionsPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()

	var organizationID, campaignID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug)
		VALUES ('Kumo recovery test', 'kumo-recovery-' || gen_random_uuid()::text)
		RETURNING id
	`).Scan(&organizationID); err != nil {
		t.Fatalf("create organization: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO campaigns (organization_id, name, status)
		VALUES ($1::uuid, 'Kumo recovery test', 'sending')
		RETURNING id
	`, organizationID).Scan(&campaignID); err != nil {
		t.Fatalf("create campaign: %v", err)
	}

	candidates := []string{
		seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "candidate-one", "subscribed", false),
		seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "candidate-two", "subscribed", false),
	}
	workerAccepted := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "worker-accepted", "subscribed", true)
	candidates = append(candidates, workerAccepted)
	for _, jobID := range candidates {
		addKumoWorkerSubmissionHistory(t, ctx, pool, jobID)
	}
	for _, eventType := range []string{"accepted", "delivered"} {
		addKumoOutcomeEvent(t, ctx, pool, candidates[0], "message", eventType)
	}
	addKumoOutcomeEvent(t, ctx, pool, candidates[1], "tracking", "delivered")
	webhooked := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "webhooked", "subscribed", false)
	suppressed := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "suppressed", "subscribed", false)
	unsubscribed := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "unsubscribed", "unsubscribed", false)
	if _, err := pool.Exec(ctx, `
		INSERT INTO delivery_journey_events (
			organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			event_type, source, source_event_id, event_timestamp, event_hash
		)
		SELECT dj.organization_id, dj.campaign_id, gen_random_uuid(), dj.contact_id, dj.id,
		       'submitted_to_mail_server', 'kumomta_webhook', 'reception', now(), 'recovery-webhook'
		FROM delivery_jobs dj WHERE dj.id = $1::uuid
	`, webhooked); err != nil {
		t.Fatalf("create KumoMTA webhook event: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO suppressions (organization_id, email, reason, source)
		SELECT organization_id, email, 'complaint', 'recovery_test'
		FROM contacts WHERE id = (
			SELECT contact_id FROM delivery_jobs WHERE id = $1::uuid
		)
	`, suppressed); err != nil {
		t.Fatalf("suppress recovery contact: %v", err)
	}

	var excluded []string
	for _, eventType := range []string{"bounced", "complained", "opened", "clicked", "unsubscribed"} {
		for _, source := range []string{"journey", "tracking", "message"} {
			marker := source + "-" + eventType
			jobID := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, marker, "subscribed", false)
			addKumoOutcomeEvent(t, ctx, pool, jobID, source, eventType)
			excluded = append(excluded, jobID)
		}
	}

	const timeout = 30 * time.Minute
	selected, err := CountStuckKumoSubmissions(ctx, pool, campaignID, timeout, 10)
	if err != nil {
		t.Fatalf("count stuck submissions: %v", err)
	}
	if selected != 3 {
		t.Fatalf("dry-run count = %d, want 3 eligible stuck rows", selected)
	}

	changed, err := RequeueStuckKumoSubmissions(ctx, pool, campaignID, timeout, 10, 1)
	if err != nil {
		t.Fatalf("requeue stuck submissions: %v", err)
	}
	if changed != 3 {
		t.Fatalf("requeue count = %d, want 3 including worker-accepted row", changed)
	}

	reapAccepted := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "worker-accepted-reaper", "subscribed", true)
	addKumoWorkerSubmissionHistory(t, ctx, pool, reapAccepted)
	reaped, err := ReapStuckKumoSubmissions(ctx, pool, timeout, 10, 10)
	if err != nil {
		t.Fatalf("reap production-shaped accepted row: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("reaper count = %d, want the worker-accepted stuck row", reaped)
	}
	assertRecoveryStates(t, ctx, pool, reapAccepted, "queued", "retryable")

	for _, jobID := range candidates {
		var jobStatus, ledgerState string
		if err := pool.QueryRow(ctx, `
			SELECT dj.status, ledger.state
			FROM delivery_jobs dj
			JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
			WHERE dj.id = $1::uuid
		`, jobID).Scan(&jobStatus, &ledgerState); err != nil {
			t.Fatalf("load requeued candidate: %v", err)
		}
		if jobStatus != "queued" || ledgerState != "retryable" {
			t.Errorf("candidate states = job %q / ledger %q, want queued / retryable", jobStatus, ledgerState)
		}
	}
	var firstAttempt, secondAttempt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT min(next_attempt_at), max(next_attempt_at)
		FROM delivery_jobs WHERE id::text = ANY($1::text[])
	`, candidates).Scan(&firstAttempt, &secondAttempt); err != nil {
		t.Fatalf("read recovery schedule: %v", err)
	}
	if secondAttempt.Sub(firstAttempt) < 24*time.Hour {
		t.Fatalf("per-day scheduling spread = %s, want at least 24h", secondAttempt.Sub(firstAttempt))
	}

	for _, jobID := range append([]string{webhooked, suppressed, unsubscribed}, excluded...) {
		var jobStatus, ledgerState string
		if err := pool.QueryRow(ctx, `
			SELECT dj.status, ledger.state
			FROM delivery_jobs dj
			JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
			WHERE dj.id = $1::uuid
		`, jobID).Scan(&jobStatus, &ledgerState); err != nil {
			t.Fatalf("load excluded row: %v", err)
		}
		if jobStatus != "submitted" || ledgerState != "in_flight" {
			t.Errorf("excluded row states = job %q / ledger %q, want submitted / in_flight", jobStatus, ledgerState)
		}
	}

	changed, err = RequeueStuckKumoSubmissions(ctx, pool, campaignID, timeout, 10, 1)
	if err != nil {
		t.Fatalf("repeat requeue: %v", err)
	}
	if changed != 0 {
		t.Fatalf("repeat requeue count = %d, want no-op", changed)
	}

	queued := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "queued-reaper", "subscribed", false)
	active := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "active-reaper", "subscribed", false)
	if _, err := pool.Exec(ctx, `UPDATE delivery_jobs SET status = 'queued' WHERE id = $1::uuid`, queued); err != nil {
		t.Fatalf("make reaper queue fixture: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'processing', processing_started_at = now()
		WHERE id = $1::uuid
	`, active); err != nil {
		t.Fatalf("make active processing fixture: %v", err)
	}
	reaped, err = ReapStuckKumoSubmissions(ctx, pool, timeout, 10, 10)
	if err != nil {
		t.Fatalf("reap stale KumoMTA submissions: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("reaper count = %d, want only the queued stale submission", reaped)
	}
	assertRecoveryStates(t, ctx, pool, queued, "queued", "retryable")
	assertRecoveryStates(t, ctx, pool, active, "processing", "in_flight")
}

func TestKumoDailyVolumeReservationsEnforceAndReleaseCapPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()
	var organizationID, campaignID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug)
		VALUES ('Kumo daily volume test', 'kumo-volume-' || gen_random_uuid()::text)
		RETURNING id
	`).Scan(&organizationID); err != nil {
		t.Fatalf("create organization: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO campaigns (organization_id, name, status)
		VALUES ($1::uuid, 'Kumo daily volume test', 'sending')
		RETURNING id
	`, organizationID).Scan(&campaignID); err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	first := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "volume-first", "subscribed", false)
	second := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "volume-second", "subscribed", false)
	third := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "volume-third", "subscribed", false)
	if _, err := pool.Exec(ctx, `
		UPDATE kumomta_submission_ledger
		SET state = 'retryable'
		WHERE delivery_job_id::text = ANY($1::text[])
	`, []string{first, second, third}); err != nil {
		t.Fatalf("reset fixture ledger rows: %v", err)
	}

	ledger := NewKumoSubmissionLedgerWithLimits(pool, 1, 0)
	if reserved, err := ledger.Reserve(ctx, first, "first-payload"); err != nil || !reserved {
		t.Fatalf("reserve first daily slot = %t, %v", reserved, err)
	}
	if _, err := ledger.Reserve(ctx, second, "second-payload"); err == nil {
		t.Fatal("second job passed a full daily cap")
	} else {
		var capErr *DailyVolumeLimitError
		if !errors.As(err, &capErr) || capErr.RetryAfter <= 0 {
			t.Fatalf("daily cap error = %T %v; want a retryable daily-cap error", err, err)
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin release reservation: %v", err)
	}
	if err := ReleaseKumoDailyReservation(ctx, tx, first); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("release first reservation: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE kumomta_submission_ledger SET state = 'retryable'
		WHERE delivery_job_id = $1::uuid
	`, first); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("make first ledger retryable: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit released slot: %v", err)
	}
	if reserved, err := ledger.Reserve(ctx, second, "second-payload"); err != nil || !reserved {
		t.Fatalf("reserve slot after release = %t, %v", reserved, err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin accepted reservation: %v", err)
	}
	if err := ConsumeKumoDailyReservation(ctx, tx, second); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("mark reservation accepted: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit accepted reservation: %v", err)
	}
	if _, err := ledger.Reserve(ctx, third, "third-payload"); err == nil {
		t.Fatal("third job passed the cap after one accepted submission")
	} else {
		var capErr *DailyVolumeLimitError
		if !errors.As(err, &capErr) {
			t.Fatalf("post-accept cap error = %T %v; want daily-cap error", err, err)
		}
	}
	var consumed, reserved int
	if err := pool.QueryRow(ctx, `
		SELECT consumed, reserved FROM kumomta_daily_volume
		WHERE sending_date = (now() AT TIME ZONE 'UTC')::date
	`).Scan(&consumed, &reserved); err != nil {
		t.Fatalf("read daily volume counters: %v", err)
	}
	if consumed != 1 || reserved != 0 {
		t.Fatalf("daily volume counters = consumed %d/reserved %d; want 1/0", consumed, reserved)
	}
}

func TestKumoGlobalMessageRateIsSharedAcrossReservationsPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()
	var organizationID, campaignID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug)
		VALUES ('Kumo rate test', 'kumo-rate-' || gen_random_uuid()::text)
		RETURNING id
	`).Scan(&organizationID); err != nil {
		t.Fatalf("create organization: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO campaigns (organization_id, name, status)
		VALUES ($1::uuid, 'Kumo rate test', 'sending')
		RETURNING id
	`, organizationID).Scan(&campaignID); err != nil {
		t.Fatalf("create campaign: %v", err)
	}
	first := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "rate-first", "subscribed", false)
	second := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "rate-second", "subscribed", false)
	if _, err := pool.Exec(ctx, `
		UPDATE kumomta_submission_ledger SET state = 'retryable'
		WHERE delivery_job_id::text = ANY($1::text[])
	`, []string{first, second}); err != nil {
		t.Fatalf("reset fixture ledger rows: %v", err)
	}
	ledger := NewKumoSubmissionLedgerWithLimits(pool, 10, 1)
	if reserved, err := ledger.Reserve(ctx, first, "first-payload"); err != nil || !reserved {
		t.Fatalf("reserve first rate slot = %t, %v", reserved, err)
	}
	if reserved, err := ledger.Reserve(ctx, first, "first-payload"); err != nil || reserved {
		t.Fatalf("repeat first reservation = %t, %v; want idempotent no-op", reserved, err)
	}
	if _, err := ledger.Reserve(ctx, second, "second-payload"); err == nil {
		t.Fatal("second worker reservation passed the global message-rate limit")
	} else {
		var rateErr *KumoGlobalRateLimitError
		if !errors.As(err, &rateErr) || rateErr.RetryAfter <= 0 {
			t.Fatalf("global rate error = %T %v; want a retryable global-rate error", err, err)
		}
	}
}

func seedStuckKumoRecoveryJob(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	organizationID, campaignID, marker, contactStatus string,
	accepted bool,
) string {
	t.Helper()
	var contactID, recipientID, jobID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO contacts (organization_id, email, status)
		VALUES ($1::uuid, $2, $3)
		RETURNING id
	`, organizationID, marker+"@example.test", contactStatus).Scan(&contactID); err != nil {
		t.Fatalf("create %s contact: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO campaign_recipients (organization_id, campaign_id, contact_id, email)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
		RETURNING id
	`, organizationID, campaignID, contactID, marker+"@example.test").Scan(&recipientID); err != nil {
		t.Fatalf("create %s campaign recipient: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO delivery_jobs (organization_id, campaign_id, contact_id, message_id, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'submitted')
		RETURNING id
	`, organizationID, campaignID, contactID, marker+"@message.test").Scan(&jobID); err != nil {
		t.Fatalf("create %s job: %v", marker, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO campaign_recipient_tracking (
			organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			tracking_id, email
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7)
	`, organizationID, campaignID, recipientID, contactID, jobID,
		"tracking-"+marker, marker+"@example.test"); err != nil {
		t.Fatalf("create %s recipient tracking: %v", marker, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO kumomta_submission_ledger (delivery_job_id, payload_hash, state, updated_at)
		VALUES ($1::uuid, 'test-hash', 'in_flight', now() - interval '1 hour')
	`, jobID); err != nil {
		t.Fatalf("create %s ledger row: %v", marker, err)
	}
	if accepted {
		if _, err := pool.Exec(ctx, `
			INSERT INTO email_tracking_events (
				organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				tracking_id, event_type, event_hash
			)
			SELECT dj.organization_id, dj.campaign_id, cr.id, dj.contact_id, dj.id,
			       crt.tracking_id, 'accepted', md5(dj.id::text || ':accepted')
			FROM delivery_jobs dj
			JOIN campaign_recipients cr ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
			JOIN campaign_recipient_tracking crt ON crt.delivery_job_id = dj.id
			WHERE dj.id = $1::uuid
		`, jobID); err != nil {
			t.Fatalf("create worker-written accepted tracking event: %v", err)
		}
	}
	return jobID
}

func addKumoWorkerSubmissionHistory(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO delivery_journey_events (
			organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			event_type, source, source_event_id, event_timestamp, event_hash
		)
		SELECT dj.organization_id, dj.campaign_id, cr.id, dj.contact_id, dj.id,
		       history.event_type, 'sendwise', history.event_type, now() - interval '1 hour',
		       dj.id::text || ':' || history.event_type
		FROM delivery_jobs dj
		JOIN campaign_recipients cr ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
		CROSS JOIN (VALUES
			('picked_up'), ('processing'), ('smtp_attempt'),
			('submitted_to_mail_server'), ('queued')
		) AS history(event_type)
		WHERE dj.id = $1::uuid
	`, jobID); err != nil {
		t.Fatalf("create normal worker journey history: %v", err)
	}
}

func addKumoOutcomeEvent(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobID, source, eventType string,
) {
	t.Helper()
	var err error
	switch source {
	case "journey":
		_, err = pool.Exec(ctx, `
			INSERT INTO delivery_journey_events (
				organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				event_type, source, source_event_id, event_timestamp, event_hash
			)
			SELECT dj.organization_id, dj.campaign_id, cr.id, dj.contact_id, dj.id,
			       $2, 'sendwise', $2, now(), dj.id::text || ':' || $2
			FROM delivery_jobs dj
			JOIN campaign_recipients cr ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
			WHERE dj.id = $1::uuid
		`, jobID, eventType)
	case "tracking":
		_, err = pool.Exec(ctx, `
			INSERT INTO email_tracking_events (
				organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				tracking_id, event_type
			)
			SELECT dj.organization_id, dj.campaign_id, cr.id, dj.contact_id, dj.id,
			       crt.tracking_id, $2
			FROM delivery_jobs dj
			JOIN campaign_recipients cr ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
			JOIN campaign_recipient_tracking crt ON crt.delivery_job_id = dj.id
			WHERE dj.id = $1::uuid
		`, jobID, eventType)
	case "message":
		_, err = pool.Exec(ctx, `
			INSERT INTO message_events
				(organization_id, campaign_id, contact_id, delivery_job_id, event_type)
			SELECT organization_id, campaign_id, contact_id, id, $2
			FROM delivery_jobs WHERE id = $1::uuid
		`, jobID, eventType)
	default:
		t.Fatalf("unknown Kumo outcome event source %q", source)
	}
	if err != nil {
		t.Fatalf("create %s %s outcome event: %v", source, eventType, err)
	}
}

func assertRecoveryStates(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID, wantJob, wantLedger string) {
	t.Helper()
	var jobStatus, ledgerState string
	if err := pool.QueryRow(ctx, `
		SELECT dj.status, ledger.state
		FROM delivery_jobs dj
		JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
		WHERE dj.id = $1::uuid
	`, jobID).Scan(&jobStatus, &ledgerState); err != nil {
		t.Fatalf("load recovery state: %v", err)
	}
	if jobStatus != wantJob || ledgerState != wantLedger {
		t.Fatalf("recovery state = job %q / ledger %q, want %q / %q",
			jobStatus, ledgerState, wantJob, wantLedger)
	}
}
