package worker

import (
	"context"
	"log/slog"
	"testing"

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
	if err := worker.recordKumoSubmission(ctx, &jobRow{ID: success.jobID}, "kumo:"+success.jobID); err != nil {
		t.Fatalf("record confirmed KumoMTA submission: %v", err)
	}
	assertKumoJobAndLedgerState(t, ctx, pool, success.jobID, "submitted", "accepted")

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
}

type kumoStateFixture struct {
	organizationID string
	campaignID     string
	contactID      string
	jobID          string
	email          string
	recipientID    string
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
