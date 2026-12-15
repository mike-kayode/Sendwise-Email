package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/khayode/email-platform/internal/campaigns"
	segmentcontacts "github.com/khayode/email-platform/internal/contacts"
	"github.com/khayode/email-platform/internal/delivery"
	"github.com/khayode/email-platform/internal/httpx"
)

const campaignColumns = `
	id, organization_id, name, subject, preview_text, sender_name, sender_email, sender_identity_id,
	COALESCE(reply_to, ''), list_id, segment_id, template_id, content, status,
	recipient_count, delivery_deadline_hours, track_opens, track_clicks, scheduled_at, started_at,
	completed_at, paused_at, delivery_deadline_at,
	COALESCE(sender_postal_address, ''), created_at, updated_at
`

type campaign struct {
	ID                    string                `json:"id"`
	OrganizationID        string                `json:"organization_id,omitempty"`
	Name                  string                `json:"name"`
	Subject               string                `json:"subject"`
	PreviewText           string                `json:"preview_text"`
	SenderName            string                `json:"sender_name"`
	SenderEmail           string                `json:"sender_email"`
	SenderIdentityID      *string               `json:"sender_identity_id"`
	ReplyTo               string                `json:"reply_to"`
	SenderPostalAddress   string                `json:"sender_postal_address"`
	ListID                *string               `json:"list_id"`
	SegmentID             *string               `json:"segment_id"`
	TemplateID            *string               `json:"template_id"`
	Content               json.RawMessage       `json:"content"`
	Status                string                `json:"status"`
	RecipientCount        int                   `json:"recipient_count"`
	DeliveryDeadlineHours int                   `json:"delivery_deadline_hours"`
	TrackOpens            bool                  `json:"track_opens"`
	TrackClicks           bool                  `json:"track_clicks"`
	ScheduledAt           *time.Time            `json:"scheduled_at"`
	StartedAt             *time.Time            `json:"started_at"`
	CompletedAt           *time.Time            `json:"completed_at"`
	PausedAt              *time.Time            `json:"paused_at"`
	DeliveryDeadlineAt    *time.Time            `json:"delivery_deadline_at"`
	CreatedAt             time.Time             `json:"created_at"`
	UpdatedAt             time.Time             `json:"updated_at"`
	Alerts                []campaignAlert       `json:"alerts,omitempty"`
	DeliveryWait          *campaignDeliveryWait `json:"delivery_wait,omitempty"`
}

type campaignDeliveryWait struct {
	DeferredCount int       `json:"deferred_count"`
	ResumeAt      time.Time `json:"resume_at"`
	Message       string    `json:"message"`
}

type campaignAlert struct {
	Type      string    `json:"type"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

func scanCampaign(row pgx.Row) (*campaign, error) {
	var c campaign
	var content []byte
	if err := row.Scan(
		&c.ID, &c.OrganizationID, &c.Name, &c.Subject, &c.PreviewText,
		&c.SenderName, &c.SenderEmail, &c.SenderIdentityID, &c.ReplyTo, &c.ListID, &c.SegmentID,
		&c.TemplateID, &content, &c.Status, &c.RecipientCount,
		&c.DeliveryDeadlineHours, &c.TrackOpens, &c.TrackClicks, &c.ScheduledAt, &c.StartedAt,
		&c.CompletedAt, &c.PausedAt, &c.DeliveryDeadlineAt,
		&c.SenderPostalAddress, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if len(content) == 0 {
		content = []byte(`{"version":1,"blocks":[]}`)
	}
	c.Content = json.RawMessage(content)
	return &c, nil
}

func (s *Server) loadCampaign(ctx context.Context, id, organizationID string) (*campaign, error) {
	return scanCampaign(s.pool.QueryRow(ctx, `
		SELECT `+campaignColumns+`
		FROM campaigns
		WHERE id = $1 AND organization_id = $2
	`, id, organizationID))
}

func (s *Server) listCampaigns(w http.ResponseWriter, r *http.Request) {
	orgID := s.organizationID(r)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	// Clients use status=all to mean "no status filter" (campaigns tabs,
	// automations view). Without this the filter matches nothing and every
	// unfiltered list renders empty.
	if strings.EqualFold(status, "all") {
		status = ""
	}
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	limit, offset := pagination(r)

	var total int
	if err := s.pool.QueryRow(r.Context(), `
		SELECT count(*) FROM campaigns
		WHERE organization_id = $1
		  AND ($2 = '' OR status = $2)
		  AND ($3 = '' OR name ILIKE '%' || $3 || '%' OR subject ILIKE '%' || $3 || '%')
	`, orgID, status, search).Scan(&total); err != nil {
		s.logger.Error("count campaigns", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaigns.")
		return
	}

	rows, err := s.pool.Query(r.Context(), `
		SELECT `+campaignColumns+`
		FROM campaigns
		WHERE organization_id = $1
		  AND ($2 = '' OR status = $2)
		  AND ($3 = '' OR name ILIKE '%' || $3 || '%' OR subject ILIKE '%' || $3 || '%')
		ORDER BY created_at DESC
		LIMIT $4 OFFSET $5
	`, orgID, status, search, limit, offset)
	if err != nil {
		s.logger.Error("list campaigns", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaigns.")
		return
	}
	defer rows.Close()

	items := make([]campaign, 0, limit)
	for rows.Next() {
		c, err := scanCampaign(rows)
		if err != nil {
			s.logger.Error("scan campaign", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaigns.")
			return
		}
		items = append(items, *c)
	}

	httpx.JSON(w, http.StatusOK, listResponse[campaign]{
		Data:       items,
		Pagination: paginationResponse{Total: total, Limit: limit, Offset: offset},
	})
}

type campaignInput struct {
	Name                  string          `json:"name"`
	Subject               string          `json:"subject"`
	PreviewText           string          `json:"preview_text"`
	SenderName            string          `json:"sender_name"`
	SenderEmail           string          `json:"sender_email"`
	SenderIdentityID      string          `json:"sender_identity_id"`
	SenderPostalAddress   string          `json:"sender_postal_address"`
	ReplyTo               string          `json:"reply_to"`
	ListID                string          `json:"list_id"`
	SegmentID             string          `json:"segment_id"`
	TemplateID            string          `json:"template_id"`
	Content               json.RawMessage `json:"content"`
	TrackOpens            *bool           `json:"track_opens"`
	TrackClicks           *bool           `json:"track_clicks"`
	ScheduledAt           *time.Time      `json:"scheduled_at"`
	DeliveryDeadlineHours *int            `json:"delivery_deadline_hours"`
}

func (s *Server) createCampaign(w http.ResponseWriter, r *http.Request) {
	var input campaignInput
	if err := httpx.Decode(w, r, &input); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_body", "The request body is invalid.")
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		httpx.Error(w, http.StatusBadRequest, "missing_name", "Campaign name is required.")
		return
	}
	if input.DeliveryDeadlineHours == nil {
		hours := campaignDeadlineHours(s.cfg.CampaignDeliveryDeadline)
		input.DeliveryDeadlineHours = &hours
	}
	if *input.DeliveryDeadlineHours < 1 || *input.DeliveryDeadlineHours > 720 {
		httpx.Error(w, http.StatusBadRequest, "invalid_delivery_deadline", "Delivery deadline must be between 1 hour and 30 days.")
		return
	}
	if input.TemplateID != "" {
		var templateSenderIdentityID *string
		err := s.pool.QueryRow(r.Context(), `
			SELECT sender_identity_id FROM templates
			WHERE id = $1 AND organization_id = $2
		`, input.TemplateID, s.organizationID(r)).Scan(&templateSenderIdentityID)
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "template_not_found", "The selected template could not be found.")
			return
		}
		if err != nil {
			s.logger.Error("check campaign template", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not check the selected template.")
			return
		}
		if input.SenderIdentityID == "" && templateSenderIdentityID != nil {
			input.SenderIdentityID = *templateSenderIdentityID
		}
	}
	if input.SenderEmail != "" {
		normalized, err := delivery.NormalizeSenderAddress(input.SenderEmail)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_sender_email", "Enter a valid sender address with a local-part of at most 64 characters.")
			return
		}
		input.SenderEmail = normalized
	}
	var senderIdentityID any
	if input.SenderIdentityID != "" {
		identity, err := s.loadVerifiedSenderIdentity(r.Context(), input.SenderIdentityID, s.organizationID(r))
		if err != nil {
			s.writeSenderIdentityLookupError(w, err)
			return
		}
		input.SenderEmail = identity.Email
		input.SenderName = identity.DisplayName
		input.ReplyTo = identity.ReplyTo
		senderIdentityID = identity.ID
	}
	if len(input.Content) == 0 {
		input.Content = json.RawMessage(`{"version":1,"blocks":[]}`)
	}
	if !json.Valid(input.Content) {
		httpx.Error(w, http.StatusBadRequest, "invalid_content", "Campaign content must be valid JSON.")
		return
	}
	c, err := scanCampaign(s.pool.QueryRow(r.Context(), `
		INSERT INTO campaigns (
			organization_id, created_by, name, subject, preview_text,
			sender_name, sender_email, sender_identity_id, sender_postal_address, reply_to, list_id, segment_id,
			template_id, content, track_opens, track_clicks, scheduled_at,
			delivery_deadline_hours
		)
		VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8::uuid, $9, $10, $11::uuid, $12::uuid,
			$13::uuid, $14::jsonb, COALESCE($15, true), COALESCE($16, true), $17, $18
		)
		RETURNING `+campaignColumns,
		s.organizationID(r), s.claims(r).Subject, input.Name,
		strings.TrimSpace(input.Subject), strings.TrimSpace(input.PreviewText),
		strings.TrimSpace(input.SenderName), strings.TrimSpace(input.SenderEmail),
		senderIdentityID, strings.TrimSpace(input.SenderPostalAddress), nullIfEmpty(input.ReplyTo),
		nullIfEmpty(input.ListID), nullIfEmpty(input.SegmentID), nullIfEmpty(input.TemplateID),
		[]byte(input.Content), input.TrackOpens, input.TrackClicks, input.ScheduledAt,
		*input.DeliveryDeadlineHours,
	))
	if err != nil {
		s.logger.Error("create campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not create the campaign.")
		return
	}

	httpx.JSON(w, http.StatusCreated, c)
}

func (s *Server) getCampaign(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadCampaign(r.Context(), r.PathValue("id"), s.organizationID(r))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("get campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load the campaign.")
		return
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT alert_type, message, created_at
		FROM campaign_alerts
		WHERE organization_id = $1 AND campaign_id = $2
		ORDER BY created_at DESC
		LIMIT 20
	`, c.OrganizationID, c.ID)
	if err != nil {
		s.logger.Error("load campaign alerts", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaign alerts.")
		return
	}
	c.Alerts = make([]campaignAlert, 0)
	for rows.Next() {
		var alert campaignAlert
		if err := rows.Scan(&alert.Type, &alert.Message, &alert.CreatedAt); err != nil {
			rows.Close()
			httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaign alerts.")
			return
		}
		c.Alerts = append(c.Alerts, alert)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.logger.Error("iterate campaign alerts", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaign alerts.")
		return
	}
	rows.Close()
	var deferredCount int
	var resumeAt pgtype.Timestamptz
	var waitReason string
	if err := s.pool.QueryRow(r.Context(), `
		SELECT count(*)::int, min(next_attempt_at), COALESCE(min(last_error), '')
		FROM delivery_jobs
		WHERE campaign_id = $1 AND organization_id = $2 AND status = 'deferred'
	`, c.ID, c.OrganizationID).Scan(&deferredCount, &resumeAt, &waitReason); err != nil {
		s.logger.Error("load deferred campaign delivery status", "error", err, "campaign_id", c.ID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load campaign delivery status.")
		return
	}
	if deferredCount > 0 && resumeAt.Valid {
		message := "Delivery is waiting for the next available sending window."
		if strings.Contains(strings.ToLower(waitReason), "warm-up") ||
			strings.Contains(strings.ToLower(waitReason), "quota") ||
			strings.Contains(strings.ToLower(waitReason), "daily limit") {
			message = "Waiting for today's sending limit; resumes " +
				resumeAt.Time.In(time.Local).Format("Jan 2 at 3:04 PM") + "."
		}
		c.DeliveryWait = &campaignDeliveryWait{
			DeferredCount: deferredCount, ResumeAt: resumeAt.Time, Message: message,
		}
	}
	httpx.JSON(w, http.StatusOK, c)
}

type campaignUpdateInput struct {
	Name                  *string         `json:"name"`
	Subject               *string         `json:"subject"`
	PreviewText           *string         `json:"preview_text"`
	SenderName            *string         `json:"sender_name"`
	SenderEmail           *string         `json:"sender_email"`
	SenderIdentityID      *string         `json:"sender_identity_id"`
	SenderPostalAddress   *string         `json:"sender_postal_address"`
	ReplyTo               *string         `json:"reply_to"`
	ListID                *string         `json:"list_id"`
	SegmentID             *string         `json:"segment_id"`
	TemplateID            *string         `json:"template_id"`
	Content               json.RawMessage `json:"content"`
	TrackOpens            *bool           `json:"track_opens"`
	TrackClicks           *bool           `json:"track_clicks"`
	ScheduledAt           *time.Time      `json:"scheduled_at"`
	DeliveryDeadlineHours *int            `json:"delivery_deadline_hours"`
}

func (s *Server) updateCampaign(w http.ResponseWriter, r *http.Request) {
	var input campaignUpdateInput
	if err := httpx.Decode(w, r, &input); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_body", "The request body is invalid.")
		return
	}
	if input.SenderEmail != nil && strings.TrimSpace(*input.SenderEmail) != "" {
		normalized, err := delivery.NormalizeSenderAddress(*input.SenderEmail)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_sender_email", "Enter a valid sender address with a local-part of at most 64 characters.")
			return
		}
		input.SenderEmail = &normalized
	}
	if input.SenderIdentityID != nil && strings.TrimSpace(*input.SenderIdentityID) != "" {
		identity, err := s.loadVerifiedSenderIdentity(r.Context(), strings.TrimSpace(*input.SenderIdentityID), s.organizationID(r))
		if err != nil {
			s.writeSenderIdentityLookupError(w, err)
			return
		}
		input.SenderIdentityID = &identity.ID
		input.SenderEmail = &identity.Email
		input.SenderName = &identity.DisplayName
		input.ReplyTo = &identity.ReplyTo
	}
	if input.Name != nil && strings.TrimSpace(*input.Name) == "" {
		httpx.Error(w, http.StatusBadRequest, "missing_name", "Campaign name is required.")
		return
	}
	if input.DeliveryDeadlineHours != nil &&
		(*input.DeliveryDeadlineHours < 1 || *input.DeliveryDeadlineHours > 720) {
		httpx.Error(w, http.StatusBadRequest, "invalid_delivery_deadline", "Delivery deadline must be between 1 hour and 30 days.")
		return
	}

	var content any
	if len(input.Content) > 0 {
		if !json.Valid(input.Content) {
			httpx.Error(w, http.StatusBadRequest, "invalid_content", "Campaign content must be valid JSON.")
			return
		}
		content = []byte(input.Content)
	}

	c, err := scanCampaign(s.pool.QueryRow(r.Context(), `
		UPDATE campaigns
		SET name = COALESCE($3, name),
		    subject = COALESCE($4, subject),
		    preview_text = COALESCE($5, preview_text),
		    sender_name = COALESCE($6, sender_name),
		    sender_email = COALESCE($7, sender_email),
		    sender_identity_id = COALESCE($8::uuid, sender_identity_id),
		    sender_postal_address = COALESCE($9, sender_postal_address),
		    reply_to = COALESCE($10, reply_to),
		    list_id = COALESCE($11::uuid, list_id),
		    segment_id = COALESCE($12::uuid, segment_id),
		    template_id = COALESCE($13::uuid, template_id),
		    content = COALESCE($14::jsonb, content),
		    track_opens = COALESCE($15, track_opens),
		    track_clicks = COALESCE($16, track_clicks),
		    scheduled_at = COALESCE($17, scheduled_at),
		    delivery_deadline_hours = COALESCE($18, delivery_deadline_hours),
		    updated_at = now()
		WHERE id = $1 AND organization_id = $2
		RETURNING `+campaignColumns,
		r.PathValue("id"), s.organizationID(r),
		input.Name, input.Subject, input.PreviewText, input.SenderName, input.SenderEmail,
		input.SenderIdentityID, input.SenderPostalAddress, input.ReplyTo, input.ListID, input.SegmentID,
		input.TemplateID, content, input.TrackOpens, input.TrackClicks, input.ScheduledAt,
		input.DeliveryDeadlineHours,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("update campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not update the campaign.")
		return
	}

	httpx.JSON(w, http.StatusOK, c)
}

func (s *Server) deleteCampaign(w http.ResponseWriter, r *http.Request) {
	tag, err := s.pool.Exec(r.Context(), `
		DELETE FROM campaigns
		WHERE id = $1 AND organization_id = $2
		  AND status IN ('draft', 'ready', 'cancelled', 'completed', 'failed')
	`, r.PathValue("id"), s.organizationID(r))
	if err != nil {
		s.logger.Error("delete campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not delete the campaign.")
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusConflict, "campaign_not_deletable", "Only draft, ready, cancelled, completed, or failed campaigns can be deleted. Cancel active campaigns first.")
		return
	}
	httpx.NoContent(w)
}

type validationCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

func (s *Server) validateCampaign(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadCampaign(r.Context(), r.PathValue("id"), s.organizationID(r))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("load campaign for validation", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not validate the campaign.")
		return
	}

	checks := make([]validationCheck, 0, 6)
	add := func(name, status, message string) {
		checks = append(checks, validationCheck{Name: name, Status: status, Message: message})
	}

	if strings.TrimSpace(c.Name) != "" {
		add("campaign_name", "pass", "Campaign has a name.")
	} else {
		add("campaign_name", "error", "Campaign name is required.")
	}

	if strings.TrimSpace(c.Subject) != "" {
		add("subject", "pass", "Subject line is set.")
	} else {
		add("subject", "error", "Subject line is required.")
	}

	if _, err := s.validateCampaignSender(r.Context(), s.organizationID(r), c); err == nil {
		add("sender", "pass", "The From address is a verified sender identity owned by this workspace.")
		add("sender_profile", "pass", "The sender profile is complete and will be included in the compliance footer.")
	} else {
		switch {
		case errors.Is(err, errSenderIdentityMissing), errors.Is(err, errSenderIdentityMismatch):
			add("sender", "error", err.Error())
		case errors.Is(err, errSenderProfileIncomplete):
			add("sender_profile", "error", err.Error())
		case errors.Is(err, errSenderDomainUnverified), errors.Is(err, errSenderDomainConflict),
			errors.Is(err, errSenderDomainMissing), errors.Is(err, errSenderDomainDisabled):
			add("sender", "error", err.Error())
		default:
			add("sender", "error", "Could not verify the sender identity and profile.")
		}
	}

	var design delivery.Design
	if err := json.Unmarshal(c.Content, &design); err == nil &&
		(len(design.Blocks) > 0 || strings.TrimSpace(design.HTML) != "" ||
			(design.Mode == "plain" && strings.TrimSpace(design.TextContent) != "")) {
		add("content", "pass", "Email content is ready.")
	} else {
		add("content", "error", "Add content to the email before sending.")
	}

	switch {
	case c.SegmentID != nil:
		var rules []byte
		err := s.pool.QueryRow(r.Context(), `
			SELECT rules FROM segments WHERE id = $1 AND organization_id = $2
		`, *c.SegmentID, s.organizationID(r)).Scan(&rules)
		if errors.Is(err, pgx.ErrNoRows) {
			add("audience", "error", "The selected segment is unavailable.")
		} else if err != nil {
			add("audience", "error", "Could not load the selected segment.")
		} else if _, _, err := segmentcontacts.CompileSegmentRules(rules, 1); err != nil {
			add("audience", "error", "The selected segment has invalid rules.")
		} else {
			add("audience", "pass", "Segment rules are valid.")
		}
	case c.ListID != nil:
		var exists bool
		if err := s.pool.QueryRow(r.Context(), `
			SELECT EXISTS (SELECT 1 FROM contact_lists WHERE id = $1 AND organization_id = $2)
		`, *c.ListID, s.organizationID(r)).Scan(&exists); err == nil && exists {
			add("audience", "pass", "Audience list exists.")
		} else {
			add("audience", "error", "The selected audience list no longer exists.")
		}
	default:
		add("audience", "warning", "No list selected; all subscribed contacts will receive this campaign.")
	}

	normalizedSender, senderErr := delivery.NormalizeSenderAddress(c.SenderEmail)
	senderDomain := ""
	if senderErr == nil {
		if idx := strings.LastIndex(normalizedSender, "@"); idx >= 0 {
			senderDomain = strings.ToLower(normalizedSender[idx+1:])
		}
	}
	if senderErr != nil || senderDomain == "" {
		add("sending_domain", "error", "Enter a valid sender email. Reserved local-parts are not allowed.")
	} else {
		var ownerConflict, verified bool
		err := s.pool.QueryRow(r.Context(), `
			SELECT owner_conflict, stalwart_authenticated
			FROM sending_domains
			WHERE organization_id = $1 AND lower(domain) = $2
		`, s.organizationID(r), senderDomain).Scan(&ownerConflict, &verified)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			add("sending_domain", "error", "Could not check sending domain verification.")
		} else if err == nil && ownerConflict {
			add("sending_domain", "error", "Domain already owned by another workspace.")
		} else if err == nil && verified {
			add("sending_domain", "pass", "Sending domain is verified.")
		} else if s.cfg.RequireVerifiedDomain {
			add("sending_domain", "error", "Verify the sending domain before sending.")
		} else {
			add("sending_domain", "warning", "Sending domain is not verified. Configure SPF, DKIM, and DMARC before production sending.")
		}
	}

	valid := true
	for _, check := range checks {
		if check.Status == "error" {
			valid = false
			break
		}
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"valid":  valid,
		"checks": checks,
	})
}

type scheduleInput struct {
	ScheduledAt time.Time `json:"scheduled_at"`
}

func (s *Server) scheduleCampaign(w http.ResponseWriter, r *http.Request) {
	var input scheduleInput
	if err := httpx.Decode(w, r, &input); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_body", "The request body is invalid.")
		return
	}
	if input.ScheduledAt.IsZero() {
		httpx.Error(w, http.StatusBadRequest, "missing_schedule", "scheduled_at is required.")
		return
	}
	if input.ScheduledAt.Before(time.Now().Add(-time.Minute)) {
		httpx.Error(w, http.StatusBadRequest, "invalid_schedule", "scheduled_at must be in the future.")
		return
	}
	c, err := s.loadCampaign(r.Context(), r.PathValue("id"), s.organizationID(r))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("load campaign before scheduling", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load the campaign.")
		return
	}
	if _, err := s.validateCampaignSender(r.Context(), s.organizationID(r), c); err != nil {
		s.writeSenderIdentityLookupError(w, err)
		return
	}

	c, err = scanCampaign(s.pool.QueryRow(r.Context(), `
		UPDATE campaigns
		SET status = 'scheduled', scheduled_at = $3, updated_at = now()
		WHERE id = $1 AND organization_id = $2 AND status IN ('draft', 'ready')
		RETURNING `+campaignColumns,
		r.PathValue("id"), s.organizationID(r), input.ScheduledAt,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusConflict, "campaign_not_schedulable", "Only draft or ready campaigns can be scheduled.")
		return
	}
	if err != nil {
		s.logger.Error("schedule campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not schedule the campaign.")
		return
	}

	httpx.JSON(w, http.StatusOK, c)
}

type campaignPreflight struct {
	RecipientCount       int64            `json:"recipient_count"`
	ProviderCounts       map[string]int64 `json:"provider_counts"`
	EstimatedCompletion  time.Time        `json:"estimated_completion_at"`
	Deadline             time.Time        `json:"deadline_at"`
	CanFinishBeforeLimit bool             `json:"can_finish_before_deadline"`
	WarmupDays           int              `json:"warmup_days"`
	EstimatedHours       int              `json:"estimated_hours"`
}

func (s *Server) campaignPreflight(w http.ResponseWriter, r *http.Request) {
	c, err := s.loadCampaign(r.Context(), r.PathValue("id"), s.organizationID(r))
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		s.logger.Error("load campaign preflight", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not estimate campaign delivery.")
		return
	}
	estimate, err := s.calculateCampaignPreflight(r.Context(), c)
	if err != nil {
		s.logger.Error("calculate campaign preflight", "error", err, "campaign_id", c.ID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not estimate campaign delivery.")
		return
	}
	httpx.JSON(w, http.StatusOK, estimate)
}

func (s *Server) calculateCampaignPreflight(ctx context.Context, c *campaign) (*campaignPreflight, error) {
	providerCounts := map[string]int64{"gmail": 0, "yahoo": 0, "outlook": 0, "generic": 0}
	var listID any
	if c.ListID != nil {
		listID = *c.ListID
	}
	snapshotCount := int64(0)
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM campaign_recipients
		WHERE campaign_id = $1::uuid AND organization_id = $2::uuid
	`, c.ID, c.OrganizationID).Scan(&snapshotCount); err != nil {
		return nil, fmt.Errorf("count campaign recipient snapshot: %w", err)
	}

	var countsSQL string
	args := []any{c.ID, c.OrganizationID}
	if snapshotCount > 0 {
		countsSQL = `
			SELECT
				count(*) FILTER (WHERE lower(split_part(c.email, '@', 2)) IN ('gmail.com', 'googlemail.com')),
				count(*) FILTER (WHERE lower(split_part(c.email, '@', 2)) LIKE 'yahoo.%'
					OR lower(split_part(c.email, '@', 2)) IN ('ymail.com', 'rocketmail.com', 'aol.com', 'aim.com')),
				count(*) FILTER (WHERE lower(split_part(c.email, '@', 2)) LIKE 'outlook.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'hotmail.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'live.%'
					OR lower(split_part(c.email, '@', 2)) IN ('msn.com')),
				count(*) FILTER (WHERE NOT (
					lower(split_part(c.email, '@', 2)) IN ('gmail.com', 'googlemail.com')
					OR lower(split_part(c.email, '@', 2)) LIKE 'yahoo.%'
					OR lower(split_part(c.email, '@', 2)) IN ('ymail.com', 'rocketmail.com', 'aol.com', 'aim.com')
					OR lower(split_part(c.email, '@', 2)) LIKE 'outlook.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'hotmail.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'live.%'
					OR lower(split_part(c.email, '@', 2)) = 'msn.com'
				))
			FROM campaign_recipients r
			JOIN contacts c
			  ON c.id = r.contact_id AND c.organization_id = r.organization_id
			 AND c.status = 'subscribed'::text
			WHERE r.campaign_id = $1::uuid AND r.organization_id = $2::uuid
			  AND NOT EXISTS (
			      SELECT 1 FROM suppressions sup
			      WHERE sup.organization_id = c.organization_id
			        AND lower(sup.email) = lower(c.email)
			  )
		`
	} else {
		predicate := ""
		if c.SegmentID != nil {
			var rules []byte
			if err := s.pool.QueryRow(ctx, `
				SELECT rules FROM segments WHERE id = $1::uuid AND organization_id = $2::uuid
			`, *c.SegmentID, c.OrganizationID).Scan(&rules); err != nil {
				return nil, fmt.Errorf("load campaign segment rules: %w", err)
			}
			compiled, segmentArgs, err := segmentcontacts.CompileSegmentRules(rules, 3)
			if err != nil {
				return nil, fmt.Errorf("compile campaign segment: %w", err)
			}
			predicate = " AND " + compiled
			args = append(args, segmentArgs...)
		}
		countsSQL = `
			SELECT
				count(*) FILTER (WHERE lower(split_part(c.email, '@', 2)) IN ('gmail.com', 'googlemail.com')),
				count(*) FILTER (WHERE lower(split_part(c.email, '@', 2)) LIKE 'yahoo.%'
					OR lower(split_part(c.email, '@', 2)) IN ('ymail.com', 'rocketmail.com', 'aol.com', 'aim.com')),
				count(*) FILTER (WHERE lower(split_part(c.email, '@', 2)) LIKE 'outlook.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'hotmail.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'live.%'
					OR lower(split_part(c.email, '@', 2)) = 'msn.com'),
				count(*) FILTER (WHERE NOT (
					lower(split_part(c.email, '@', 2)) IN ('gmail.com', 'googlemail.com')
					OR lower(split_part(c.email, '@', 2)) LIKE 'yahoo.%'
					OR lower(split_part(c.email, '@', 2)) IN ('ymail.com', 'rocketmail.com', 'aol.com', 'aim.com')
					OR lower(split_part(c.email, '@', 2)) LIKE 'outlook.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'hotmail.%'
					OR lower(split_part(c.email, '@', 2)) LIKE 'live.%'
					OR lower(split_part(c.email, '@', 2)) = 'msn.com'
				))
			FROM contacts c
			WHERE c.organization_id = $2::uuid
			  AND c.status = 'subscribed'
			  AND ($1::uuid IS NULL OR EXISTS (
			      SELECT 1 FROM contact_list_members m
			      WHERE m.contact_id = c.id AND m.list_id = $1::uuid
			        AND m.unsubscribed_at IS NULL
			  ))
			  AND NOT EXISTS (
			      SELECT 1 FROM suppressions sup
			      WHERE sup.organization_id = c.organization_id
			        AND lower(sup.email) = lower(c.email)
			  )
		` + predicate
		if listID == nil {
			args[0] = nil
		} else {
			args[0] = listID
		}
	}
	var gmail, yahoo, outlook, generic int64
	if err := s.pool.QueryRow(ctx, countsSQL, args...).Scan(&gmail, &yahoo, &outlook, &generic); err != nil {
		return nil, fmt.Errorf("count campaign recipients by provider: %w", err)
	}
	providerCounts["gmail"] = gmail
	providerCounts["yahoo"] = yahoo
	providerCounts["outlook"] = outlook
	providerCounts["generic"] = generic
	total := gmail + yahoo + outlook + generic

	remainingToday, dailyCap, err := s.campaignWarmupCapacity(ctx, c.OrganizationID, c.SenderEmail)
	if err != nil {
		return nil, err
	}
	if dailyCap <= 0 {
		dailyCap = s.cfg.MaxDailyEmails
	}
	if dailyCap <= 0 {
		dailyCap = 10000
	}
	todayCapacity := remainingToday
	if todayCapacity <= 0 {
		todayCapacity = 0
	}
	leftAfterToday := max(total-todayCapacity, int64(0))
	additionalDays := 0
	if leftAfterToday > 0 {
		additionalDays = int((leftAfterToday + int64(dailyCap) - 1) / int64(dailyCap))
	}

	maxProviderSeconds := float64(0)
	for provider, count := range providerCounts {
		providerRate := float64(max(s.cfg.RecipientDomainDefault, 1))
		domain := map[string]string{
			"gmail": "gmail.com", "yahoo": "yahoo.com", "outlook": "outlook.com",
		}[provider]
		if configured := s.cfg.RecipientDomainRates[domain]; domain != "" && configured > 0 {
			providerRate = float64(configured)
		}
		if s.cfg.CampaignTransport == "kumomta" {
			shapingRate := 1.0
			injectRate := s.cfg.KumoInjectRate
			if injectRate <= 0 {
				injectRate = 3
			}
			if float64(injectRate) < shapingRate {
				shapingRate = float64(injectRate)
			}
			providerRate = min(providerRate, shapingRate)
		}
		seconds := float64(count) / providerRate
		if seconds > maxProviderSeconds {
			maxProviderSeconds = seconds
		}
	}
	now := time.Now().UTC()
	estimated := now.Add(time.Duration(additionalDays)*24*time.Hour +
		time.Duration(maxProviderSeconds*float64(time.Second)))
	deadlineHours := c.DeliveryDeadlineHours
	if deadlineHours < 1 {
		deadlineHours = campaignDeadlineHours(s.cfg.CampaignDeliveryDeadline)
	}
	deadline := now.Add(time.Duration(deadlineHours) * time.Hour)
	estimatedHours := int((estimated.Sub(now) + time.Hour - 1) / time.Hour)
	warmupDays := additionalDays + 1
	if total == 0 {
		warmupDays = 0
	}
	return &campaignPreflight{
		RecipientCount: total, ProviderCounts: providerCounts,
		EstimatedCompletion: estimated, Deadline: deadline,
		CanFinishBeforeLimit: !estimated.After(deadline),
		WarmupDays:           warmupDays,
		EstimatedHours:       estimatedHours,
	}, nil
}

func (s *Server) campaignWarmupCapacity(ctx context.Context, organizationID, senderEmail string) (int64, int, error) {
	domain := strings.ToLower(senderDomain(senderEmail))
	if domain == "" {
		return int64(s.cfg.MaxDailyEmails), s.cfg.MaxDailyEmails, nil
	}
	var domainID string
	if err := s.pool.QueryRow(ctx, `
		SELECT id::text FROM sending_domains
		WHERE organization_id = $1::uuid AND lower(domain) = $2
		ORDER BY created_at LIMIT 1
	`, organizationID, domain).Scan(&domainID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return int64(s.cfg.MaxDailyEmails), s.cfg.MaxDailyEmails, nil
		}
		return 0, 0, fmt.Errorf("find sending domain for campaign preflight: %w", err)
	}
	details, err := s.loadWarmupDetails(ctx, domainID, organizationID)
	if err != nil {
		return 0, 0, fmt.Errorf("load sending-domain warm-up capacity: %w", err)
	}
	remaining := max(details.EffectiveCapToday-details.UsageToday.Reserved, 0)
	return int64(remaining), details.EffectiveCapToday, nil
}

func (s *Server) sendCampaign(w http.ResponseWriter, r *http.Request) {
	orgID := s.organizationID(r)
	campaignID := r.PathValue("id")
	var sendOptions struct {
		SplitAcrossDays bool `json:"split_across_days"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&sendOptions); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Campaign send options must be valid JSON.")
			return
		}
	}

	c, err := s.loadCampaign(r.Context(), campaignID, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
		return
	}
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load the campaign.")
		return
	}
	if _, err := s.validateCampaignSender(r.Context(), orgID, c); err != nil {
		s.writeSenderIdentityLookupError(w, err)
		return
	}

	switch c.Status {
	case "draft", "ready", "scheduled":
	case "paused":
		httpx.Error(w, http.StatusConflict, "campaign_paused", "Resume the campaign before sending it.")
		return
	default:
		httpx.Error(w, http.StatusConflict, "campaign_not_sendable", "The campaign is not in a sendable state.")
		return
	}
	preflight, err := s.calculateCampaignPreflight(r.Context(), c)
	if err != nil {
		s.logger.Error("calculate campaign launch preflight", "error", err, "campaign_id", campaignID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not estimate campaign delivery.")
		return
	}
	if !preflight.CanFinishBeforeLimit && !sendOptions.SplitAcrossDays {
		httpx.Error(w, http.StatusConflict, "campaign_deadline_too_short",
			"Estimated delivery exceeds this campaign's deadline. Review the estimate and choose to split delivery across days.")
		return
	}
	if sendOptions.SplitAcrossDays && !preflight.CanFinishBeforeLimit {
		requiredHours := preflight.EstimatedHours + 1
		if requiredHours > 720 {
			httpx.Error(w, http.StatusConflict, "campaign_estimate_exceeds_max_deadline",
				"Estimated delivery exceeds the maximum 30-day campaign deadline.")
			return
		}
		if _, err := s.pool.Exec(r.Context(), `
			UPDATE campaigns
			SET delivery_deadline_hours = GREATEST(delivery_deadline_hours, $3),
			    updated_at = now()
			WHERE id = $1::uuid AND organization_id = $2::uuid
			  AND status IN ('draft'::text, 'ready'::text, 'scheduled'::text)
		`, campaignID, orgID, requiredHours); err != nil {
			s.logger.Error("extend campaign deadline for split delivery", "error", err, "campaign_id", campaignID)
			httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not extend the campaign deadline.")
			return
		}
		preflight.Deadline = time.Now().UTC().Add(time.Duration(requiredHours) * time.Hour)
		preflight.CanFinishBeforeLimit = true
	}
	remainingToday, err := s.warmupRemainingToday(r.Context(), orgID, c.SenderEmail)
	if err != nil {
		s.logger.Error("calculate campaign warm-up plan", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not calculate the sending-domain warm-up plan.")
		return
	}

	tag, err := s.pool.Exec(r.Context(), `
		UPDATE campaigns
		SET status = 'processing', started_at = COALESCE(started_at, now()), updated_at = now()
		WHERE id = $1 AND organization_id = $2 AND status IN ('draft', 'ready', 'scheduled')
	`, campaignID, orgID)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not start the campaign.")
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusConflict, "campaign_busy", "The campaign is already being processed.")
		return
	}

	queued, queueErr := s.campaigns.Queue(r.Context(), campaignID, orgID)
	if queueErr != nil {
		_, _ = s.pool.Exec(r.Context(), `
			UPDATE campaigns SET status = 'failed', updated_at = now()
			WHERE id = $1 AND organization_id = $2
		`, campaignID, orgID)
		s.writeQueueError(w, queueErr)
		return
	}

	updated, _ := s.loadCampaign(r.Context(), campaignID, orgID)
	httpx.JSON(w, http.StatusAccepted, map[string]any{
		"campaign":     updated,
		"queued_jobs":  queued,
		"send_today":   min(queued, remainingToday),
		"queued_later": max(queued-min(queued, remainingToday), 0),
		"preflight":    preflight,
	})
}

func (s *Server) warmupRemainingToday(ctx context.Context, organizationID, senderEmail string) (int, error) {
	domain := strings.ToLower(senderDomain(senderEmail))
	if domain == "" {
		return 0, nil
	}
	var domainID string
	if err := s.pool.QueryRow(ctx, `
		SELECT id::text FROM sending_domains
		WHERE organization_id = $1 AND lower(domain) = $2
		ORDER BY created_at LIMIT 1
	`, organizationID, domain).Scan(&domainID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("find sending domain for warm-up capacity: %w", err)
	}
	details, err := s.loadWarmupDetails(ctx, domainID, organizationID)
	if err != nil {
		return 0, fmt.Errorf("load sending-domain warm-up usage: %w", err)
	}
	return max(details.EffectiveCapToday-details.UsageToday.Reserved, 0), nil
}

func senderDomain(email string) string {
	_, domain, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return ""
	}
	return domain
}

func campaignDeadlineHours(deadline time.Duration) int {
	if deadline <= 0 {
		return 12
	}
	hours := int((deadline + time.Hour - 1) / time.Hour)
	if hours > 720 {
		return 720
	}
	return hours
}

func (s *Server) pauseCampaign(w http.ResponseWriter, r *http.Request) {
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE campaigns
		SET status = 'paused', paused_at = now(), updated_at = now()
		WHERE id = $1 AND organization_id = $2
		  AND status IN ('scheduled', 'processing', 'sending')
	`, r.PathValue("id"), s.organizationID(r))
	if err != nil {
		s.logger.Error("pause campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not pause the campaign.")
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusConflict, "campaign_not_pausable", "The campaign cannot be paused in its current state.")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "paused"})
}

func (s *Server) resumeCampaign(w http.ResponseWriter, r *http.Request) {
	orgID := s.organizationID(r)
	campaignID := r.PathValue("id")

	tag, err := s.pool.Exec(r.Context(), `
		UPDATE campaigns
		SET status = 'sending', updated_at = now()
		WHERE id = $1 AND organization_id = $2 AND status = 'paused'
	`, campaignID, orgID)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not resume the campaign.")
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Error(w, http.StatusConflict, "campaign_not_paused", "The campaign is not paused.")
		return
	}

	queued, err := s.campaigns.Queue(r.Context(), campaignID, orgID)
	if err != nil {
		_, _ = s.pool.Exec(r.Context(), `
			UPDATE campaigns SET status = 'paused', updated_at = now()
			WHERE id = $1 AND organization_id = $2
		`, campaignID, orgID)
		s.writeQueueError(w, err)
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"status":      "sending",
		"queued_jobs": queued,
	})
}

func (s *Server) cancelCampaign(w http.ResponseWriter, r *http.Request) {
	orgID := s.organizationID(r)
	campaignID := r.PathValue("id")

	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not cancel the campaign.")
		return
	}
	defer tx.Rollback(r.Context())

	if err := cancelCampaignInTx(r.Context(), tx, campaignID, orgID); errors.Is(err, errCampaignNotCancellable) {
		httpx.Error(w, http.StatusConflict, "campaign_not_cancellable", "The campaign cannot be cancelled in its current state.")
		return
	} else if err != nil {
		s.logger.Error("cancel campaign", "error", err, "campaign_id", campaignID)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not cancel the campaign.")
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not cancel the campaign.")
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

var errCampaignNotCancellable = errors.New("campaign is not cancellable")

func cancelCampaignInTx(ctx context.Context, tx pgx.Tx, campaignID, organizationID string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE campaigns
		SET status = 'cancelled', completed_at = now(), updated_at = now()
		WHERE id = $1 AND organization_id = $2
		  AND status IN ('draft', 'ready', 'scheduled', 'processing', 'sending', 'paused')
	`, campaignID, organizationID)
	if err != nil {
		return fmt.Errorf("mark campaign cancelled: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errCampaignNotCancellable
	}
	if _, err := tx.Exec(ctx, `
		UPDATE delivery_jobs
		SET status = 'cancelled', last_error = 'campaign_cancelled', updated_at = now()
		WHERE campaign_id = $1 AND organization_id = $2
		  AND status IN ('queued', 'processing', 'deferred')
	`, campaignID, organizationID); err != nil {
		return fmt.Errorf("cancel pending delivery jobs: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE campaign_recipients
		SET status = 'skipped'
		WHERE campaign_id = $1 AND organization_id = $2 AND status = 'pending'
	`, campaignID, organizationID); err != nil {
		return fmt.Errorf("skip pending campaign recipients: %w", err)
	}
	return nil
}

func (s *Server) writeQueueError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, campaigns.ErrInvalidSender):
		httpx.Error(w, http.StatusBadRequest, "invalid_sender_email", "Enter a valid sender email and use a non-reserved local-part.")
	case errors.Is(err, campaigns.ErrDomainUnverified):
		httpx.Error(w, http.StatusBadRequest, "sending_domain_unverified", "Verify the sender domain with Stalwart before sending.")
	case errors.Is(err, campaigns.ErrDomainConflict):
		httpx.Error(w, http.StatusBadRequest, "sending_domain_conflict", "Domain already owned by another workspace.")
	case errors.Is(err, campaigns.ErrPostalAddress):
		httpx.Error(w, http.StatusBadRequest, "postal_address_required", "Add the sender's postal address before sending.")
	case errors.Is(err, campaigns.ErrSenderIdentity):
		httpx.Error(w, http.StatusBadRequest, "sender_identity_required", "Choose a verified sender identity owned by this workspace.")
	case errors.Is(err, campaigns.ErrSenderProfile):
		httpx.Error(w, http.StatusBadRequest, "sender_profile_incomplete", "Complete the sender profile before sending campaigns.")
	case errors.Is(err, campaigns.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "campaign_not_found", "The campaign could not be found.")
	case errors.Is(err, campaigns.ErrSegmentNotFound), errors.Is(err, campaigns.ErrInvalidSegment):
		httpx.Error(w, http.StatusBadRequest, "invalid_segment", "The campaign segment is unavailable or has invalid rules.")
	case errors.Is(err, campaigns.ErrInvalidState):
		httpx.Error(w, http.StatusConflict, "campaign_invalid_state", "The campaign is not in a sendable state.")
	default:
		s.logger.Error("queue campaign", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not queue the campaign.")
	}
}
