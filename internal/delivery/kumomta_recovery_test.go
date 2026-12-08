package delivery

import (
	"context"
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
	accepted := seedStuckKumoRecoveryJob(t, ctx, pool, organizationID, campaignID, "accepted", "subscribed", true)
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

	const timeout = 30 * time.Minute
	selected, err := CountStuckKumoSubmissions(ctx, pool, campaignID, timeout, 10)
	if err != nil {
		t.Fatalf("count stuck submissions: %v", err)
	}
	if selected != 2 {
		t.Fatalf("dry-run count = %d, want 2 eligible stuck rows", selected)
	}

	changed, err := RequeueStuckKumoSubmissions(ctx, pool, campaignID, timeout, 1, 1)
	if err != nil {
		t.Fatalf("requeue stuck submissions: %v", err)
	}
	if changed != 1 {
		t.Fatalf("first requeue count = %d, want 1", changed)
	}
	changed, err = RequeueStuckKumoSubmissions(ctx, pool, campaignID, timeout, 1, 1)
	if err != nil {
		t.Fatalf("second paced requeue: %v", err)
	}
	if changed != 1 {
		t.Fatalf("second requeue count = %d, want 1", changed)
	}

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
		FROM delivery_jobs WHERE id IN ($1::uuid, $2::uuid)
	`, candidates[0], candidates[1]).Scan(&firstAttempt, &secondAttempt); err != nil {
		t.Fatalf("read recovery schedule: %v", err)
	}
	if secondAttempt.Sub(firstAttempt) < 24*time.Hour {
		t.Fatalf("per-day scheduling spread = %s, want at least 24h", secondAttempt.Sub(firstAttempt))
	}

	for _, jobID := range []string{accepted, webhooked, suppressed, unsubscribed} {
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
	reaped, err := ReapStuckKumoSubmissions(ctx, pool, timeout, 10, 10)
	if err != nil {
		t.Fatalf("reap stale KumoMTA submissions: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("reaper count = %d, want only the queued stale submission", reaped)
	}
	assertRecoveryStates(t, ctx, pool, queued, "queued", "retryable")
	assertRecoveryStates(t, ctx, pool, active, "processing", "in_flight")
}

func seedStuckKumoRecoveryJob(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	organizationID, campaignID, marker, contactStatus string,
	accepted bool,
) string {
	t.Helper()
	var contactID, jobID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO contacts (organization_id, email, status)
		VALUES ($1::uuid, $2, $3)
		RETURNING id
	`, organizationID, marker+"@example.test", contactStatus).Scan(&contactID); err != nil {
		t.Fatalf("create %s contact: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO delivery_jobs (organization_id, campaign_id, contact_id, message_id, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'submitted')
		RETURNING id
	`, organizationID, campaignID, contactID, marker+"@message.test").Scan(&jobID); err != nil {
		t.Fatalf("create %s job: %v", marker, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO kumomta_submission_ledger (delivery_job_id, payload_hash, state, updated_at)
		VALUES ($1::uuid, 'test-hash', 'in_flight', now() - interval '1 hour')
	`, jobID); err != nil {
		t.Fatalf("create %s ledger row: %v", marker, err)
	}
	if accepted {
		if _, err := pool.Exec(ctx, `
			INSERT INTO message_events
				(organization_id, campaign_id, contact_id, delivery_job_id, event_type)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'accepted')
		`, organizationID, campaignID, contactID, jobID); err != nil {
			t.Fatalf("create accepted event: %v", err)
		}
	}
	return jobID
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
