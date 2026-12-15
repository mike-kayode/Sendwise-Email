package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/khayode/email-platform/internal/auth"
)

func TestRetryFailedKumoCampaignRecipientsRequeuesOnlySafeFailures(t *testing.T) {
	if integrationPool == nil {
		t.Skip("no database available")
	}

	owner := seedIntegrationUser(
		t,
		"retry-campaign-"+uuid.NewString()+"@example.test",
		"retry-campaign-password",
		"Retry Campaign Owner",
		"Retry Campaign Workspace",
	)
	ctx := context.Background()
	campaignID := uuid.NewString()
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaigns (id, organization_id, name, status, recipient_count)
		VALUES ($1::uuid, $2::uuid, 'Retry campaign fixture', 'completed'::text, 5)
	`, campaignID, owner.Organization.ID); err != nil {
		t.Fatalf("insert retry campaign: %v", err)
	}
	defer integrationPool.Exec(context.Background(),
		`DELETE FROM organizations WHERE id = $1::uuid`, owner.Organization.ID)

	type retryJob struct {
		name            string
		contactStatus   string
		jobStatus       string
		recipientStatus string
		priorEvent      string
		suppressed      bool
		deadLettered    bool
		ledgerState     string
	}
	jobs := []retryJob{
		{name: "eligible", contactStatus: "subscribed", jobStatus: "failed", recipientStatus: "failed", priorEvent: "failed", ledgerState: "rejected"},
		{name: "attempt-cap", contactStatus: "subscribed", jobStatus: "failed", recipientStatus: "failed", priorEvent: "failed", deadLettered: true, ledgerState: "retryable"},
		{name: "suppressed", contactStatus: "subscribed", jobStatus: "failed", recipientStatus: "failed", suppressed: true},
		{name: "unsubscribed", contactStatus: "unsubscribed", jobStatus: "failed", recipientStatus: "failed"},
		{name: "already-accepted", contactStatus: "subscribed", jobStatus: "failed", recipientStatus: "failed", priorEvent: "accepted"},
		{name: "hard-bounce", contactStatus: "subscribed", jobStatus: "bounced", recipientStatus: "bounced", priorEvent: "bounced"},
	}
	jobIDs := make(map[string]string, len(jobs))
	for _, fixture := range jobs {
		contactID, jobID := uuid.NewString(), uuid.NewString()
		jobIDs[fixture.name] = jobID
		email := fixture.name + "-" + uuid.NewString() + "@example.test"
		if _, err := integrationPool.Exec(ctx, `
			INSERT INTO contacts (id, organization_id, email, status)
			VALUES ($1::uuid, $2::uuid, $3::text, $4::text)
		`, contactID, owner.Organization.ID, email, fixture.contactStatus); err != nil {
			t.Fatalf("insert %s contact: %v", fixture.name, err)
		}
		var recipientID string
		if err := integrationPool.QueryRow(ctx, `
			INSERT INTO campaign_recipients (organization_id, campaign_id, contact_id, email, status)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::text, $5::text)
			RETURNING id::text
		`, owner.Organization.ID, campaignID, contactID, email, fixture.recipientStatus).Scan(&recipientID); err != nil {
			t.Fatalf("insert %s campaign recipient: %v", fixture.name, err)
		}
		attempts := 4
		if fixture.deadLettered {
			attempts = 24
		}
		ledgerState := fixture.ledgerState
		if ledgerState == "" {
			ledgerState = "rejected"
		}
		if _, err := integrationPool.Exec(ctx, `
			INSERT INTO delivery_jobs
				(id, organization_id, campaign_id, contact_id, message_id, status,
				 attempts, last_error, warmup_reserved_on, dead_lettered_at)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::text, $6::text,
			        $7, 'KumoMTA retry limit reached', CURRENT_DATE,
			        CASE WHEN $8::boolean THEN now() ELSE NULL END)
		`, jobID, owner.Organization.ID, campaignID, contactID, "retry-"+jobID,
			fixture.jobStatus, attempts, fixture.deadLettered); err != nil {
			t.Fatalf("insert %s delivery job: %v", fixture.name, err)
		}
		if _, err := integrationPool.Exec(ctx, `
			INSERT INTO kumomta_submission_ledger (delivery_job_id, payload_hash, state)
			VALUES ($1::uuid, 'initial-payload-hash'::text, $2::text)
		`, jobID, ledgerState); err != nil {
			t.Fatalf("insert %s KumoMTA ledger row: %v", fixture.name, err)
		}
		if fixture.deadLettered {
			if _, err := integrationPool.Exec(ctx, `
				INSERT INTO dead_letter_queue
					(organization_id, campaign_id, contact_id, delivery_job_id,
					 reason, attempts, last_error)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid,
				        'kumomta_retry_attempts_exceeded', $5, 'KumoMTA retry limit reached')
			`, owner.Organization.ID, campaignID, contactID, jobID, attempts); err != nil {
				t.Fatalf("insert %s dead-letter row: %v", fixture.name, err)
			}
		}
		if fixture.priorEvent != "" {
			if _, err := integrationPool.Exec(ctx, `
				INSERT INTO message_events
					(organization_id, campaign_id, contact_id, delivery_job_id, event_type)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::text)
			`, owner.Organization.ID, campaignID, contactID, jobID, fixture.priorEvent); err != nil {
				t.Fatalf("insert %s message event: %v", fixture.name, err)
			}
		}
		if fixture.suppressed {
			if _, err := integrationPool.Exec(ctx, `
				INSERT INTO suppressions (organization_id, email, reason, source)
				VALUES ($1::uuid, $2::text, 'manual'::text, 'test'::text)
			`, owner.Organization.ID, email); err != nil {
				t.Fatalf("suppress %s contact: %v", fixture.name, err)
			}
		}
		if fixture.name == "eligible" {
			if _, err := integrationPool.Exec(ctx, `
				INSERT INTO campaign_recipient_tracking
					(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
					 tracking_id, email, delivery_status, failed_at, journey_status,
					 journey_last_event_at, journey_reason, journey_attempts)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
				        $6::text, $7::text, 'failed'::text, now(), 'failed'::text,
				        now(), 'KumoMTA rejected injection'::text, 1)
			`, owner.Organization.ID, campaignID, recipientID, contactID, jobID,
				"retry-tracking-"+jobID, email); err != nil {
				t.Fatalf("insert eligible recipient tracking: %v", err)
			}
		}
	}

	server := newIntegrationServer(t)
	server.cfg.CampaignTransport = "kumomta"
	response := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/retry-failed", "", owner.AccessToken)
	assertStatus(t, response, http.StatusOK)
	var result struct {
		Retried int64 `json:"retried"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode retry result: %v", err)
	}
	if result.Retried != 2 {
		t.Fatalf("retried = %d, want both eligible jobs; response: %s", result.Retried, response.Body.String())
	}

	var campaignStatus string
	if err := integrationPool.QueryRow(ctx, `
		SELECT status FROM campaigns WHERE id = $1::uuid
	`, campaignID).Scan(&campaignStatus); err != nil {
		t.Fatalf("load campaign status after retry: %v", err)
	}
	if campaignStatus != "sending" {
		t.Fatalf("campaign status = %q, want sending", campaignStatus)
	}
	var jobStatus, lastError, ledgerState, recipientStatus string
	var attempts int
	var warmupReservedToday bool
	if err := integrationPool.QueryRow(ctx, `
		SELECT dj.status, COALESCE(dj.last_error, ''), dj.attempts,
		       COALESCE(dj.warmup_reserved_on = CURRENT_DATE, false),
		       ledger.state, cr.status
		FROM delivery_jobs dj
		JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
		JOIN campaign_recipients cr
		  ON cr.campaign_id = dj.campaign_id AND cr.contact_id = dj.contact_id
		WHERE dj.id = $1::uuid
	`, jobIDs["eligible"]).Scan(
		&jobStatus, &lastError, &attempts, &warmupReservedToday, &ledgerState, &recipientStatus,
	); err != nil {
		t.Fatalf("load eligible retry state: %v", err)
	}
	if jobStatus != "queued" || lastError != "" || attempts != 0 ||
		!warmupReservedToday || ledgerState != "retryable" || recipientStatus != "pending" {
		t.Fatalf("eligible retry state = job:%q error:%q attempts:%d warmup:%t ledger:%q recipient:%q",
			jobStatus, lastError, attempts, warmupReservedToday, ledgerState, recipientStatus)
	}

	var trackingStatus, journeyStatus string
	if err := integrationPool.QueryRow(ctx, `
		SELECT delivery_status, journey_status
		FROM campaign_recipient_tracking
		WHERE delivery_job_id = $1::uuid
	`, jobIDs["eligible"]).Scan(&trackingStatus, &journeyStatus); err != nil {
		t.Fatalf("load eligible retry tracking: %v", err)
	}
	if trackingStatus != "queued" || journeyStatus != "queued" {
		t.Fatalf("retry tracking statuses = %q/%q, want queued/queued", trackingStatus, journeyStatus)
	}
	var retryJobStatus string
	var retryAttempts int
	var retryDeadLettered bool
	var retryLedgerState string
	if err := integrationPool.QueryRow(ctx, `
		SELECT dj.status, dj.attempts, dj.dead_lettered_at IS NOT NULL, ledger.state
		FROM delivery_jobs dj
		JOIN kumomta_submission_ledger ledger ON ledger.delivery_job_id = dj.id
		WHERE dj.id = $1::uuid
	`, jobIDs["attempt-cap"]).Scan(
		&retryJobStatus, &retryAttempts, &retryDeadLettered, &retryLedgerState,
	); err != nil {
		t.Fatalf("load retry-limit job state: %v", err)
	}
	if retryJobStatus != "queued" || retryAttempts != 0 || retryDeadLettered || retryLedgerState != "retryable" {
		t.Fatalf("retry-limit job state = %q/%d/dead-lettered:%t/ledger:%q; want queued/0/not-dead-lettered/retryable",
			retryJobStatus, retryAttempts, retryDeadLettered, retryLedgerState)
	}
	var unreplayedDeadLetters int
	if err := integrationPool.QueryRow(ctx, `
		SELECT count(*)::int FROM dead_letter_queue
		WHERE delivery_job_id = $1::uuid AND replayed_at IS NULL
	`, jobIDs["attempt-cap"]).Scan(&unreplayedDeadLetters); err != nil {
		t.Fatalf("count un-replayed dead-letter rows: %v", err)
	}
	if unreplayedDeadLetters != 0 {
		t.Fatalf("unreplayed dead-letter rows = %d, want 0", unreplayedDeadLetters)
	}
	var retryJourneyEvents int
	if err := integrationPool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM delivery_journey_events
		WHERE delivery_job_id = $1::uuid
		  AND event_type = 'queued'::text
		  AND source_event_id LIKE 'manual-retry:%'
	`, jobIDs["eligible"]).Scan(&retryJourneyEvents); err != nil {
		t.Fatalf("count retry journey events: %v", err)
	}
	if retryJourneyEvents != 1 {
		t.Fatalf("manual retry journey events = %d, want 1", retryJourneyEvents)
	}

	secondResponse := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/retry-failed", "", owner.AccessToken)
	assertStatus(t, secondResponse, http.StatusOK)
	if err := json.Unmarshal(secondResponse.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode repeated retry result: %v", err)
	}
	if result.Retried != 0 {
		t.Fatalf("repeated retry requeued %d jobs; want no duplicate retry", result.Retried)
	}

	for _, name := range []string{"suppressed", "unsubscribed", "already-accepted", "hard-bounce"} {
		var got string
		if err := integrationPool.QueryRow(ctx, `
			SELECT status FROM delivery_jobs WHERE id = $1::uuid
		`, jobIDs[name]).Scan(&got); err != nil {
			t.Fatalf("load %s job status: %v", name, err)
		}
		want := "failed"
		if name == "hard-bounce" {
			want = "bounced"
		}
		if got != want {
			t.Errorf("%s job status = %q, want unchanged %q", name, got, want)
		}
	}
}

func TestRetryFailedCampaignRecipientsRequiresOwnerAdminAndKumoMTA(t *testing.T) {
	if integrationPool == nil {
		t.Skip("no database available")
	}

	owner := seedIntegrationUser(
		t,
		"retry-auth-"+uuid.NewString()+"@example.test",
		"retry-auth-password",
		"Retry Auth Owner",
		"Retry Auth Workspace",
	)
	ctx := context.Background()
	campaignID := uuid.NewString()
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaigns (id, organization_id, name, status)
		VALUES ($1::uuid, $2::uuid, 'Retry auth fixture', 'completed'::text)
	`, campaignID, owner.Organization.ID); err != nil {
		t.Fatalf("insert retry authorization campaign: %v", err)
	}
	defer integrationPool.Exec(context.Background(),
		`DELETE FROM organizations WHERE id = $1::uuid`, owner.Organization.ID)

	server := newIntegrationServer(t)
	server.cfg.CampaignTransport = "kumomta"
	unauthenticated := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/retry-failed", "", "")
	assertStatus(t, unauthenticated, http.StatusUnauthorized)

	managerToken, err := integrationTokens.IssueAccess(
		owner.User.ID, owner.Organization.ID, auth.RoleManager,
	)
	if err != nil {
		t.Fatalf("issue manager access token: %v", err)
	}
	manager := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/retry-failed", "", managerToken)
	assertStatus(t, manager, http.StatusForbidden)

	adminToken, err := integrationTokens.IssueAccess(
		owner.User.ID, owner.Organization.ID, auth.RoleAdmin,
	)
	if err != nil {
		t.Fatalf("issue admin access token: %v", err)
	}
	admin := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/retry-failed", "", adminToken)
	assertStatus(t, admin, http.StatusOK)

	server.cfg.CampaignTransport = "stalwart"
	wrongTransport := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/retry-failed", "", owner.AccessToken)
	assertStatus(t, wrongTransport, http.StatusConflict)
}
