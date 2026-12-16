package worker

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khayode/email-platform/internal/config"
	"github.com/khayode/email-platform/internal/delivery"
	"github.com/khayode/email-platform/internal/testutil"
)

func TestKumoSubmissionStateTransitionsPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()
	worker := &Worker{
		cfg:    config.Config{CampaignTransport: "kumomta"},
		pool:   pool,
		logger: slog.Default(),
	}

	success := seedKumoStateJob(t, ctx, pool, "success")
	if err := worker.recordKumoSubmission(ctx, kumoStateJobRow(success), "kumo:"+success.jobID); err != nil {
		t.Fatalf("record confirmed KumoMTA submission: %v", err)
	}
	assertKumoJobAndLedgerState(t, ctx, pool, success.jobID, "submitted", "accepted")
	assertKumoAcceptedTrackingAndStats(t, ctx, pool, success, 1, 1)

	recovered := seedKumoStateJob(t, ctx, pool, "recovered-stale-accepted")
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
	`, recovered.jobID); err != nil {
		t.Fatalf("seed stale worker-accepted tracking row: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO sending_domain_daily_stats
			(organization_id, domain, sending_day, successful_count)
		VALUES ($1::uuid, 'example.test', CURRENT_DATE, 1)
	`, recovered.organizationID); err != nil {
		t.Fatalf("seed pre-recovery successful count: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO usage_records (organization_id, metric, quantity)
		VALUES ($1::uuid, 'email_submitted', 1)
	`, recovered.organizationID); err != nil {
		t.Fatalf("seed pre-recovery submitted usage: %v", err)
	}
	if err := worker.recordKumoSubmission(ctx, kumoStateJobRow(recovered), "kumo:"+recovered.jobID); err != nil {
		t.Fatalf("record recovered KumoMTA submission: %v", err)
	}
	assertKumoAcceptedTrackingAndStats(t, ctx, pool, recovered, 1, 1)
	if err := worker.recordKumoSubmission(ctx, kumoStateJobRow(recovered), "duplicate-kumo:"+recovered.jobID); err != nil {
		t.Fatalf("repeat durable KumoMTA submission: %v", err)
	}
	assertKumoAcceptedTrackingAndStats(t, ctx, pool, recovered, 1, 1)

	failure := seedKumoStateJob(t, ctx, pool, "failure")
	row := &jobRow{
		ID:             failure.jobID,
		OrganizationID: failure.organizationID,
		CampaignID:     failure.campaignID,
		ContactID:      failure.contactID,
		Email:          failure.email,
		Attempts:       0,
		MaxAttempts:    5,
	}
	if _, err := worker.handleSendFailure(ctx, row, &delivery.ProviderError{
		Temporary: true,
		Message:   "KumoMTA injection failed",
	}); err != nil {
		t.Fatalf("defer failed KumoMTA submission: %v", err)
	}
	assertKumoJobAndLedgerState(t, ctx, pool, failure.jobID, "deferred", "retryable")
	assertKumoAcceptedTrackingAndStats(t, ctx, pool, failure, 0, 0)
}

func TestKumoRetryAttemptLimitDeadLettersAndPreservesManualRetryPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()
	fixture := seedKumoStateJob(t, ctx, pool, "attempt-limit")
	if _, err := pool.Exec(ctx, `
		UPDATE delivery_jobs SET attempts = $2 WHERE id = $1::uuid
	`, fixture.jobID, kumoRetryMaxAttempts-1); err != nil {
		t.Fatalf("seed KumoMTA retry attempts: %v", err)
	}

	worker := &Worker{
		cfg:    config.Config{CampaignTransport: "kumomta"},
		pool:   pool,
		logger: slog.Default(),
	}
	row := kumoStateJobRow(fixture)
	row.Attempts = kumoRetryMaxAttempts - 1
	if _, err := worker.handleSendFailure(ctx, row, &delivery.ProviderError{
		Temporary: true,
		Message:   "KumoMTA injection timed out",
	}); err != nil {
		t.Fatalf("dead-letter KumoMTA job at retry limit: %v", err)
	}

	var status, lastError, ledgerState, reason string
	var attempts int
	var deadLettered bool
	if err := pool.QueryRow(ctx, `
		SELECT dj.status, dj.attempts, dj.dead_lettered_at IS NOT NULL,
		       dj.last_error, ledger.state, dlq.reason
		FROM delivery_jobs dj
		JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
		JOIN dead_letter_queue dlq ON dlq.delivery_job_id = dj.id
		WHERE dj.id = $1::uuid
	`, fixture.jobID).Scan(&status, &attempts, &deadLettered, &lastError, &ledgerState, &reason); err != nil {
		t.Fatalf("load KumoMTA attempt-limit state: %v", err)
	}
	if status != "failed" || attempts != kumoRetryMaxAttempts || !deadLettered ||
		ledgerState != "retryable" || reason != "kumomta_retry_attempts_exceeded" ||
		!strings.Contains(lastError, "KumoMTA injection timed out") {
		t.Fatalf("KumoMTA attempt-limit state = %q/%d/dead-lettered:%t/ledger:%q/reason:%q/error:%q",
			status, attempts, deadLettered, ledgerState, reason, lastError)
	}
}

func TestReconcileDeliveryJourneysReapsProductionShapedKumoRowPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()
	fixture := seedKumoStateJob(t, ctx, pool, "reconcile-stale-accepted")
	if _, err := pool.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'submitted', accepted_at = now() - interval '1 hour',
		    updated_at = now() - interval '1 hour'
		WHERE id = $1::uuid
	`, fixture.jobID); err != nil {
		t.Fatalf("make Kumo job submitted and stale: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE kumomta_submission_ledger
		SET updated_at = now() - interval '1 hour'
		WHERE delivery_job_id = $1::uuid
	`, fixture.jobID); err != nil {
		t.Fatalf("make Kumo ledger stale: %v", err)
	}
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
	`, fixture.jobID); err != nil {
		t.Fatalf("seed worker-written accepted tracking event: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO delivery_journey_events (
			organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			event_type, source, source_event_id, event_timestamp, event_hash
		)
		SELECT dj.organization_id, dj.campaign_id, cr.id, dj.contact_id, dj.id,
		       history.event_type, 'sendwise', history.event_type,
		       now() - interval '1 hour', dj.id::text || ':' || history.event_type
		FROM delivery_jobs dj
		JOIN campaign_recipients cr ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
		CROSS JOIN (VALUES
			('picked_up'), ('processing'), ('smtp_attempt'),
			('submitted_to_mail_server'), ('queued')
		) AS history(event_type)
		WHERE dj.id = $1::uuid
	`, fixture.jobID); err != nil {
		t.Fatalf("seed normal worker journey history: %v", err)
	}

	var logOutput bytes.Buffer
	worker := &Worker{
		cfg: config.Config{
			CampaignTransport:   "kumomta",
			KumoInflightTimeout: 30 * time.Minute,
		},
		pool:   pool,
		logger: slog.New(slog.NewTextHandler(&logOutput, nil)),
	}
	worker.reconcileDeliveryJourneys(ctx)
	assertKumoJobAndLedgerState(t, ctx, pool, fixture.jobID, "queued", "retryable")
	if countOccurrences(logOutput.String(), "kumomta reaper: candidates=1 requeued=1") != 1 {
		t.Fatalf("reaper log = %q, want one count-only summary", logOutput.String())
	}
	if strings.Contains(logOutput.String(), fixture.email) {
		t.Fatal("reaper log contains recipient data")
	}
	worker.reconcileDeliveryJourneys(ctx)
	if countOccurrences(logOutput.String(), "kumomta reaper: candidates=") != 1 {
		t.Fatalf("reaper emitted more than one summary within an hour: %q", logOutput.String())
	}
}

type kumoStateFixture struct {
	organizationID string
	campaignID     string
	contactID      string
	jobID          string
	email          string
	recipientID    string
}

func TestKumoProviderGateRequiresConfiguredAddressFamilyPostgres(t *testing.T) {
	pool := testutil.NewPostgres(t)
	ctx := context.Background()
	worker := &Worker{
		cfg: config.Config{
			CampaignTransport:           "kumomta",
			KumoPreferIPv6:              true,
			KumoEgressIPv6Source:        "2001:db8::1",
			DeliveryEgressGateEnabled:   true,
			DeliveryEgressCheckInterval: 15 * time.Minute,
		},
		pool:   pool,
		logger: slog.Default(),
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO delivery_egress_targets (target, status, checked_at, detail, probe_family)
		VALUES ('gmail', 'blocked', now(), 'IPv4 failure', 'ipv4')
	`); err != nil {
		t.Fatalf("seed stale-family provider status: %v", err)
	}
	if blocked, _ := worker.deliveryEgressBlockedForRecipient(ctx, "member@gmail.com"); blocked {
		t.Fatal("IPv4 block incorrectly blocked a preferred IPv6 route")
	}
	if _, err := pool.Exec(ctx, `
		UPDATE delivery_egress_targets
		SET probe_family = 'ipv6', detail = 'IPv6 failure'
		WHERE target = 'gmail'
	`); err != nil {
		t.Fatalf("set configured-family provider status: %v", err)
	}
	if blocked, _ := worker.deliveryEgressBlockedForRecipient(ctx, "member@gmail.com"); !blocked {
		t.Fatal("fresh IPv6 block did not block the preferred IPv6 route")
	}
}

func seedKumoStateJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, marker string) kumoStateFixture {
	t.Helper()
	fixture := kumoStateFixture{email: marker + "@example.test"}
	if err := pool.QueryRow(ctx, `
		INSERT INTO organizations (name, slug)
		VALUES ('Kumo state test', 'kumo-state-' || gen_random_uuid()::text)
		RETURNING id
	`).Scan(&fixture.organizationID); err != nil {
		t.Fatalf("create %s organization: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO contacts (organization_id, email, status)
		VALUES ($1::uuid, $2, 'subscribed')
		RETURNING id
	`, fixture.organizationID, fixture.email).Scan(&fixture.contactID); err != nil {
		t.Fatalf("create %s contact: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO campaigns (organization_id, name, status)
		VALUES ($1::uuid, 'Kumo state test', 'sending')
		RETURNING id
	`, fixture.organizationID).Scan(&fixture.campaignID); err != nil {
		t.Fatalf("create %s campaign: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO delivery_jobs (organization_id, campaign_id, contact_id, message_id, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'processing')
		RETURNING id
	`, fixture.organizationID, fixture.campaignID, fixture.contactID, marker+"@message.test").Scan(&fixture.jobID); err != nil {
		t.Fatalf("create %s job: %v", marker, err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO campaign_recipients (organization_id, campaign_id, contact_id, email)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4)
		RETURNING id
	`, fixture.organizationID, fixture.campaignID, fixture.contactID, fixture.email).Scan(&fixture.recipientID); err != nil {
		t.Fatalf("create %s recipient snapshot: %v", marker, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO campaign_recipient_tracking
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id, tracking_id, email)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7)
	`, fixture.organizationID, fixture.campaignID, fixture.recipientID, fixture.contactID,
		fixture.jobID, "tracking-"+marker, fixture.email); err != nil {
		t.Fatalf("create %s recipient tracking: %v", marker, err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO kumomta_submission_ledger (delivery_job_id, payload_hash, state)
		VALUES ($1::uuid, 'test-hash', 'in_flight')
	`, fixture.jobID); err != nil {
		t.Fatalf("create %s ledger row: %v", marker, err)
	}
	return fixture
}

func kumoStateJobRow(fixture kumoStateFixture) *jobRow {
	return &jobRow{
		ID:             fixture.jobID,
		OrganizationID: fixture.organizationID,
		CampaignID:     fixture.campaignID,
		RecipientID:    fixture.recipientID,
		ContactID:      fixture.contactID,
		Email:          fixture.email,
		SenderEmail:    "sender@example.test",
		Status:         "processing",
		Attempts:       0,
		MaxAttempts:    5,
	}
}

func assertKumoAcceptedTrackingAndStats(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	fixture kumoStateFixture,
	wantTrackingEvents, wantAggregateCount int,
) {
	t.Helper()
	var trackingEvents, successfulCount, usageCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM email_tracking_events
		WHERE delivery_job_id = $1::uuid AND event_type = 'accepted'
	`, fixture.jobID).Scan(&trackingEvents); err != nil {
		t.Fatalf("count accepted tracking events: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(sum(successful_count), 0)::int
		FROM sending_domain_daily_stats
		WHERE organization_id = $1::uuid
	`, fixture.organizationID).Scan(&successfulCount); err != nil {
		t.Fatalf("count successful sends: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM usage_records
		WHERE organization_id = $1::uuid AND metric = 'email_submitted'
	`, fixture.organizationID).Scan(&usageCount); err != nil {
		t.Fatalf("count submitted usage: %v", err)
	}
	if trackingEvents != wantTrackingEvents || successfulCount != wantAggregateCount || usageCount != wantAggregateCount {
		t.Fatalf("Kumo tracking/stats = events %d, successful %d, usage %d; want events %d and aggregate %d",
			trackingEvents, successfulCount, usageCount, wantTrackingEvents, wantAggregateCount)
	}
}

func countOccurrences(value, fragment string) int {
	return strings.Count(value, fragment)
}

func assertKumoJobAndLedgerState(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	jobID, wantJob, wantLedger string,
) {
	t.Helper()
	var jobStatus, ledgerState string
	if err := pool.QueryRow(ctx, `
		SELECT dj.status, ledger.state
		FROM delivery_jobs dj
		JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
		WHERE dj.id = $1::uuid
	`, jobID).Scan(&jobStatus, &ledgerState); err != nil {
		t.Fatalf("load KumoMTA job and ledger state: %v", err)
	}
	if jobStatus != wantJob || ledgerState != wantLedger {
		t.Fatalf("KumoMTA states = job %q / ledger %q, want %q / %q",
			jobStatus, ledgerState, wantJob, wantLedger)
	}
}
