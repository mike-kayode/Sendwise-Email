package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/khayode/email-platform/internal/campaigns"
)

func TestCampaignPreflightAndHealthPostgres(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for campaign preflight and health integration")
	}
	owner := seedIntegrationUser(
		t,
		"campaign-health-"+uuid.NewString()+"@example.test",
		"campaign-health-password",
		"Campaign Health Owner",
		"Campaign Health Workspace",
	)
	ctx := context.Background()
	campaignID := uuid.NewString()
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaigns (
			id, organization_id, name, subject, sender_name, sender_email, content,
			status, delivery_deadline_hours
		)
		VALUES ($1::uuid, $2::uuid, 'Health fixture', 'Test', 'Sendwise',
		        'sender@example.test', '{}'::jsonb, 'completed', 12)
	`, campaignID, owner.Organization.ID); err != nil {
		t.Fatalf("insert campaign: %v", err)
	}
	defer integrationPool.Exec(context.Background(),
		`DELETE FROM organizations WHERE id = $1::uuid`, owner.Organization.ID)

	providers := []string{
		"gmail-recipient@gmail.com",
		"yahoo-recipient@yahoo.com",
		"outlook-recipient@outlook.com",
		"generic-recipient@example.net",
	}
	var injectedContactID, injectedRecipientID, injectedJobID string
	for index, email := range providers {
		var contactID, recipientID string
		if err := integrationPool.QueryRow(ctx, `
			INSERT INTO contacts (organization_id, email, status)
			VALUES ($1::uuid, $2::text, 'subscribed')
			RETURNING id::text
		`, owner.Organization.ID, email).Scan(&contactID); err != nil {
			t.Fatalf("insert %s contact: %v", email, err)
		}
		if err := integrationPool.QueryRow(ctx, `
			INSERT INTO campaign_recipients
				(organization_id, campaign_id, contact_id, email, status)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::text, 'pending')
			RETURNING id::text
		`, owner.Organization.ID, campaignID, contactID, email).Scan(&recipientID); err != nil {
			t.Fatalf("insert %s campaign recipient: %v", email, err)
		}
		if index == 0 {
			injectedContactID = contactID
			injectedRecipientID = recipientID
		}
	}
	if err := integrationPool.QueryRow(ctx, `
		INSERT INTO delivery_jobs
			(organization_id, campaign_id, contact_id, message_id, status, created_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'health-message', 'submitted',
		        now() - interval '20 minutes')
		RETURNING id::text
	`, owner.Organization.ID, campaignID, injectedContactID).Scan(&injectedJobID); err != nil {
		t.Fatalf("insert submitted delivery job: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO kumomta_submission_ledger (delivery_job_id, payload_hash, state)
		VALUES ($1::uuid, 'health-payload', 'accepted')
	`, injectedJobID); err != nil {
		t.Fatalf("insert KumoMTA ledger: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaign_recipient_tracking
			(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
			 tracking_id, email, delivery_status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
		        'health-tracking', 'gmail-recipient@gmail.com', 'accepted')
	`, owner.Organization.ID, campaignID, injectedRecipientID, injectedContactID, injectedJobID); err != nil {
		t.Fatalf("insert tracking row: %v", err)
	}

	server := newIntegrationServer(t)
	response := doRequest(t, server, http.MethodGet,
		"/api/v1/campaigns/"+campaignID+"/preflight", "", owner.AccessToken)
	assertStatus(t, response, http.StatusOK)
	var preflight struct {
		RecipientCount int64            `json:"recipient_count"`
		ProviderCounts map[string]int64 `json:"provider_counts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &preflight); err != nil {
		t.Fatalf("decode preflight: %v", err)
	}
	if preflight.RecipientCount != 4 ||
		preflight.ProviderCounts["gmail"] != 1 ||
		preflight.ProviderCounts["yahoo"] != 1 ||
		preflight.ProviderCounts["outlook"] != 1 ||
		preflight.ProviderCounts["generic"] != 1 {
		t.Fatalf("preflight = %#v; want four recipients across four providers", preflight)
	}

	response = doRequest(t, server, http.MethodGet,
		"/api/v1/campaigns/"+campaignID+"/health", "", owner.AccessToken)
	assertStatus(t, response, http.StatusOK)
	var health struct {
		Injected           int64 `json:"injected"`
		KumoMTAQueue       int64 `json:"kumomta_queue"`
		Delivered          int64 `json:"delivered"`
		NoDeliveryAlert    bool  `json:"no_delivery_alert"`
		OldestAgeSeconds   int64 `json:"oldest_undelivered_age_seconds"`
		WebhookBacklogSize int64 `json:"webhook_backlog_size"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode campaign health: %v", err)
	}
	if health.Injected != 1 || health.KumoMTAQueue != 1 || health.Delivered != 0 ||
		!health.NoDeliveryAlert || health.OldestAgeSeconds < 15*60 {
		t.Fatalf("health = %#v; want injected/queued 1, undelivered alert, age >=15m", health)
	}
}

func TestCampaignLaunchRequiresSplitWhenEstimateExceedsDeadlinePostgres(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for campaign launch preflight integration")
	}
	owner := seedIntegrationUser(
		t,
		"campaign-preflight-"+uuid.NewString()+"@example.test",
		"campaign-preflight-password",
		"Campaign Preflight Owner",
		"Campaign Preflight Workspace",
	)
	ctx := context.Background()
	campaignID, identityID := uuid.NewString(), uuid.NewString()
	domain := "preflight-" + strings.ReplaceAll(owner.Organization.ID, "-", "") + ".example.test"
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO sending_domains (
			organization_id, domain, status, warmup_daily_cap_override,
			warmup_override_expires_at, warmup_override_reason,
			warmup_override_set_by, warmup_override_set_at
		)
		VALUES ($1::uuid, $2::text, 'verified', 10000, now() + interval '3 days',
		        'integration test capacity', $3::uuid, now())
	`, owner.Organization.ID, domain, owner.User.ID); err != nil {
		t.Fatalf("insert sending domain: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO sender_identities (id, organization_id, domain, local_part, display_name)
		VALUES ($1::uuid, $2::uuid, $3::text, 'sender', 'Sendwise')
	`, identityID, owner.Organization.ID, domain); err != nil {
		t.Fatalf("insert sender identity: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO sender_profiles (organization_id, company_name, website, support_email)
		VALUES ($1::uuid, 'Example Co', 'https://example.test', 'support@example.test')
	`, owner.Organization.ID); err != nil {
		t.Fatalf("insert sender profile: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaigns (
			id, organization_id, name, subject, sender_name, sender_email,
			sender_identity_id, content, status, delivery_deadline_hours
		)
		VALUES ($1::uuid, $2::uuid, 'Preflight fixture', 'Test', 'Sendwise',
		        $4::text, $3::uuid, '{}'::jsonb, 'ready', 1)
	`, campaignID, owner.Organization.ID, identityID, "sender@"+domain); err != nil {
		t.Fatalf("insert campaign: %v", err)
	}
	defer integrationPool.Exec(context.Background(),
		`DELETE FROM organizations WHERE id = $1::uuid`, owner.Organization.ID)
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO contacts (organization_id, email, status)
		SELECT $1::uuid, 'preflight-' || value::text || '-' || gen_random_uuid()::text || '@gmail.com',
		       'subscribed'::text
		FROM generate_series(1, 3700) value
	`, owner.Organization.ID); err != nil {
		t.Fatalf("insert campaign audience: %v", err)
	}

	server := newIntegrationServer(t)
	server.campaigns = campaigns.NewService(integrationPool, nil, slog.Default(), 3, false)
	response := doRequest(t, server, http.MethodPost, "/api/v1/campaigns/"+campaignID+"/send", "", owner.AccessToken)
	assertStatus(t, response, http.StatusConflict)
	if !strings.Contains(response.Body.String(), "campaign_deadline_too_short") {
		t.Fatalf("short-deadline response = %s; want campaign_deadline_too_short", response.Body.String())
	}
	var status string
	if err := integrationPool.QueryRow(ctx, `
		SELECT status FROM campaigns WHERE id = $1::uuid
	`, campaignID).Scan(&status); err != nil {
		t.Fatalf("load campaign status after blocked launch: %v", err)
	}
	if status != "ready" {
		t.Fatalf("campaign status after blocked launch = %q; want ready", status)
	}

	response = doRequest(t, server, http.MethodPost, "/api/v1/campaigns/"+campaignID+"/send",
		`{"split_across_days":true}`, owner.AccessToken)
	assertStatus(t, response, http.StatusAccepted)
	var deadlineHours, recipientCount int
	if err := integrationPool.QueryRow(ctx, `
		SELECT delivery_deadline_hours, recipient_count
		FROM campaigns WHERE id = $1::uuid
	`, campaignID).Scan(&deadlineHours, &recipientCount); err != nil {
		t.Fatalf("load campaign after split launch: %v", err)
	}
	if deadlineHours <= 1 || recipientCount != 3700 {
		t.Fatalf("campaign deadline/recipient count = %d/%d; want extended deadline and 3700 recipients",
			deadlineHours, recipientCount)
	}
}

func TestResendUndeliveredCampaignExcludesDeliveredAndSuppressedPostgres(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for campaign resend integration")
	}
	owner := seedIntegrationUser(
		t,
		"campaign-resend-"+uuid.NewString()+"@example.test",
		"campaign-resend-password",
		"Campaign Resend Owner",
		"Campaign Resend Workspace",
	)
	ctx := context.Background()
	campaignID := uuid.NewString()
	senderIdentityID := uuid.NewString()
	domain := "resend-" + strings.ReplaceAll(owner.Organization.ID, "-", "") + ".example.test"
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO sending_domains (organization_id, domain, status)
		VALUES ($1::uuid, $2::text, 'verified')
	`, owner.Organization.ID, domain); err != nil {
		t.Fatalf("insert sending domain: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO sender_identities (id, organization_id, domain, local_part, display_name)
		VALUES ($1::uuid, $2::uuid, $3::text, 'sender', 'Sendwise')
	`, senderIdentityID, owner.Organization.ID, domain); err != nil {
		t.Fatalf("insert sender identity: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO sender_profiles (organization_id, company_name, website, support_email)
		VALUES ($1::uuid, 'Example Co', 'https://example.test', 'support@example.test')
	`, owner.Organization.ID); err != nil {
		t.Fatalf("insert sender profile: %v", err)
	}
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO campaigns (
			id, organization_id, name, subject, sender_name, sender_email,
			sender_identity_id, content, status, delivery_deadline_hours
		)
		VALUES ($1::uuid, $2::uuid, 'Resend source', 'Test', 'Sendwise',
		        $4::text, $3::uuid, '{}'::jsonb, 'completed', 12)
	`, campaignID, owner.Organization.ID, senderIdentityID, "sender@"+domain); err != nil {
		t.Fatalf("insert source campaign: %v", err)
	}
	defer integrationPool.Exec(context.Background(),
		`DELETE FROM organizations WHERE id = $1::uuid`, owner.Organization.ID)

	type recipientFixture struct {
		name       string
		status     string
		event      string
		jobStatus  string
		suppressed bool
	}
	fixtures := []recipientFixture{
		{name: "eligible", status: "subscribed", jobStatus: "cancelled"},
		{name: "delivered", status: "subscribed", event: "delivered", jobStatus: "submitted"},
		{name: "bounced", status: "subscribed", event: "bounced", jobStatus: "bounced"},
		{name: "suppressed", status: "subscribed", jobStatus: "cancelled", suppressed: true},
		{name: "unsubscribed", status: "unsubscribed", jobStatus: "cancelled"},
		{name: "accepted", status: "subscribed", event: "accepted", jobStatus: "submitted"},
		{name: "active", status: "subscribed", jobStatus: "queued"},
	}
	for _, fixture := range fixtures {
		email := fixture.name + "-" + uuid.NewString() + "@example.test"
		var contactID, recipientID, jobID string
		if err := integrationPool.QueryRow(ctx, `
			INSERT INTO contacts (organization_id, email, status)
			VALUES ($1::uuid, $2::text, $3::text)
			RETURNING id::text
		`, owner.Organization.ID, email, fixture.status).Scan(&contactID); err != nil {
			t.Fatalf("insert %s contact: %v", fixture.name, err)
		}
		if err := integrationPool.QueryRow(ctx, `
			INSERT INTO campaign_recipients
				(organization_id, campaign_id, contact_id, email, status)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::text, 'skipped')
			RETURNING id::text
		`, owner.Organization.ID, campaignID, contactID, email).Scan(&recipientID); err != nil {
			t.Fatalf("insert %s source recipient: %v", fixture.name, err)
		}
		if err := integrationPool.QueryRow(ctx, `
			INSERT INTO delivery_jobs
				(organization_id, campaign_id, contact_id, message_id, status, last_error)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::text, $5::text, 'deadline')
			RETURNING id::text
		`, owner.Organization.ID, campaignID, contactID, "message-"+contactID, fixture.jobStatus).Scan(&jobID); err != nil {
			t.Fatalf("insert %s source job: %v", fixture.name, err)
		}
		trackingStatus := "failed"
		if fixture.event != "" {
			trackingStatus = fixture.event
		}
		if _, err := integrationPool.Exec(ctx, `
			INSERT INTO campaign_recipient_tracking
				(organization_id, campaign_id, recipient_id, contact_id, delivery_job_id,
				 tracking_id, email, delivery_status)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::text, $7::text, $8::text)
		`, owner.Organization.ID, campaignID, recipientID, contactID, jobID,
			"tracking-"+contactID, email, trackingStatus); err != nil {
			t.Fatalf("insert %s source tracking: %v", fixture.name, err)
		}
		if fixture.suppressed {
			if _, err := integrationPool.Exec(ctx, `
				INSERT INTO suppressions (organization_id, email, reason, source)
				VALUES ($1::uuid, $2::text, 'manual', 'test')
			`, owner.Organization.ID, email); err != nil {
				t.Fatalf("suppress %s contact: %v", fixture.name, err)
			}
		}
	}

	server := newIntegrationServer(t)
	server.campaigns = campaigns.NewService(integrationPool, nil, slog.Default(), 3, false)
	response := doRequest(t, server, http.MethodPost,
		"/api/v1/campaigns/"+campaignID+"/resend-undelivered", "", owner.AccessToken)
	assertStatus(t, response, http.StatusAccepted)
	var result struct {
		CampaignID string `json:"campaign_id"`
		QueuedJobs int    `json:"queued_jobs"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode resend response: %v", err)
	}
	if result.CampaignID == "" || result.QueuedJobs != 1 {
		t.Fatalf("resend result = %#v; want exactly one eligible recipient", result)
	}
	var snapshotCount int
	if err := integrationPool.QueryRow(ctx, `
		SELECT count(*)::int FROM campaign_recipients WHERE campaign_id = $1::uuid
	`, result.CampaignID).Scan(&snapshotCount); err != nil {
		t.Fatalf("count resend recipients: %v", err)
	}
	if snapshotCount != 1 {
		t.Fatalf("resend recipient snapshot count = %d, want 1", snapshotCount)
	}
}
