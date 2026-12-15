package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khayode/email-platform/internal/auth"
	"github.com/khayode/email-platform/internal/campaigns"
	"github.com/khayode/email-platform/internal/config"
	"github.com/khayode/email-platform/internal/deliveryjourney"
	"github.com/khayode/email-platform/internal/httpx"
	"github.com/khayode/email-platform/internal/kit"
	"github.com/khayode/email-platform/internal/observability"
)

type Server struct {
	cfg                    config.Config
	pool                   *pgxpool.Pool
	tokens                 *auth.Manager
	campaigns              *campaigns.Service
	apiKeys                *auth.Service
	delivery               *DeliveryHandler
	journeyReconciler      *deliveryjourney.Reconciler
	dnsResolver            DNSResolver
	stalwartDomainHoster   stalwartDomainHoster
	logger                 *slog.Logger
	formConfirmationSender func(context.Context, string, string, string) error
	contactNotifier        func(context.Context, string, string, string, string) error
	contactLimiter         *kit.RateLimiter
}

func New(
	cfg config.Config,
	pool *pgxpool.Pool,
	tokens *auth.Manager,
	campaignService *campaigns.Service,
	apiKeyService *auth.Service,
	publisher publisher,
	logger *slog.Logger,
) *Server {
	server := &Server{
		cfg:            cfg,
		pool:           pool,
		tokens:         tokens,
		campaigns:      campaignService,
		apiKeys:        apiKeyService,
		delivery:       NewDeliveryHandler(pool, tokens, logger, nil, publisher, cfg.WebhookSecret, cfg.KumoWebhookSecret, cfg.JWTSecret, cfg.BounceDomain, cfg.MaxBounceRate, cfg.MaxComplaintRate),
		dnsResolver:    newDNSResolver(cfg.DNSResolverAddr, cfg.DNSResolverTimeout),
		logger:         logger,
		contactLimiter: kit.NewRateLimiter(5, 3),
	}
	if cfg.StalwartAdminUsername != "" && cfg.StalwartAdminPassword != "" {
		server.journeyReconciler = deliveryjourney.NewReconciler(
			pool, cfg.StalwartManagementURL, cfg.StalwartAdminUsername,
			cfg.StalwartAdminPassword, cfg.BounceDomain,
		)
	}
	server.stalwartDomainHoster = stalwartDomainProvisionFunc(func(ctx context.Context, domain string) error {
		return ensureStalwartDomain(ctx, cfg, domain)
	})
	server.formConfirmationSender = func(ctx context.Context, to, formName, confirmURL string) error {
		return sendFormConfirmationEmail(ctx, cfg, to, formName, confirmURL)
	}
	server.contactNotifier = func(ctx context.Context, name, email, topic, message string) error {
		if cfg.ContactNotifyEmail == "" {
			return nil
		}
		return sendContactNotification(ctx, cfg, name, email, topic, message)
	}
	return server
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.Handle("GET /metrics", observability.MetricsHandler())
	internalAdmin := kit.Chain(http.HandlerFunc(s.internalAdmin), kit.ServiceAuth(s.cfg.ServiceToken))
	mux.Handle("GET /internal/admin/domains", internalAdmin)
	mux.Handle("GET /internal/admin/domains/{id}", internalAdmin)
	mux.Handle("GET /internal/admin/domains/{id}/quotas", kit.Chain(
		http.HandlerFunc(s.getAdminDomainQuotas), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("PUT /internal/admin/domains/{id}/quotas", kit.Chain(
		http.HandlerFunc(s.updateAdminDomainQuotas), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/domains/{id}/warmup", kit.Chain(
		http.HandlerFunc(s.getAdminDomainWarmup), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("PUT /internal/admin/domains/{id}/warmup-override", kit.Chain(
		http.HandlerFunc(s.setAdminDomainWarmupOverride), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("DELETE /internal/admin/domains/{id}/warmup-override", kit.Chain(
		http.HandlerFunc(s.clearAdminDomainWarmupOverride), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/domains/{id}/warmup-graduation", kit.Chain(
		http.HandlerFunc(s.graduateAdminDomainWarmup), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("DELETE /internal/admin/domains/{id}/warmup-graduation", kit.Chain(
		http.HandlerFunc(s.revokeAdminDomainWarmupGraduation), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/quota-defaults", kit.Chain(
		http.HandlerFunc(s.getAdminQuotaDefaults), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("PUT /internal/admin/quota-defaults", kit.Chain(
		http.HandlerFunc(s.updateAdminQuotaDefaults), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/quotas/near-limit", kit.Chain(
		http.HandlerFunc(s.getAdminQuotasNearLimit), kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/domains/{id}/verify", kit.Chain(
		http.HandlerFunc(s.recheckAdminDomain),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("PATCH /internal/admin/domains/{id}/disabled", kit.Chain(
		http.HandlerFunc(s.setAdminDomainDisabled),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("DELETE /internal/admin/domains/{id}", kit.Chain(
		http.HandlerFunc(s.deleteAdminDomain),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/workspaces/{id}/status", kit.Chain(
		http.HandlerFunc(s.adminWorkspaceStatus),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("PATCH /internal/admin/workspaces/{id}/status", kit.Chain(
		http.HandlerFunc(s.setAdminWorkspaceSuspended),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/domains/{id}/resolve-conflict", kit.Chain(
		http.HandlerFunc(s.resolveAdminDomainConflict),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/campaigns", kit.Chain(
		http.HandlerFunc(s.listAdminCampaigns),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/campaigns/{id}/stop", kit.Chain(
		http.HandlerFunc(s.stopAdminCampaign),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/campaigns/{id}/delivery", kit.Chain(
		http.HandlerFunc(s.getAdminCampaignDelivery),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/delivery-journey/backfill", kit.Chain(
		http.HandlerFunc(s.backfillAdminDeliveryJourneys),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/campaigns/{id}/resume-deferred", kit.Chain(
		http.HandlerFunc(s.resumeAdminCampaignDeferredJobs),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/campaigns/{id}/replay-dead-letter", kit.Chain(
		http.HandlerFunc(s.replayAdminCampaignDeadLetters),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/transactional-messages", kit.Chain(
		http.HandlerFunc(s.searchAdminTransactionalMessages),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/overview", kit.Chain(
		http.HandlerFunc(s.getAdminOperationalMetrics),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("GET /internal/admin/suppressions", kit.Chain(
		http.HandlerFunc(s.listAdminSuppressions),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("POST /internal/admin/suppressions", kit.Chain(
		http.HandlerFunc(s.createAdminSuppression),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))
	mux.Handle("DELETE /internal/admin/suppressions/{id}", kit.Chain(
		http.HandlerFunc(s.deleteAdminSuppression),
		kit.ServiceAuth(s.cfg.ServiceToken),
	))

	mux.HandleFunc("POST /api/v1/auth/register", s.legacyAuthEmailRoute)
	mux.HandleFunc("POST /api/v1/auth/login", s.login)
	mux.HandleFunc("GET /api/v1/auth/verify", s.verifyAccount)
	mux.HandleFunc("POST /api/v1/auth/forgot-password", s.legacyAuthEmailRoute)
	mux.HandleFunc("POST /api/v1/auth/reset-password", s.resetPassword)

	mux.HandleFunc("POST /api/v1/public/subscribe", s.publicSubscribe)
	mux.Handle("POST /api/v1/public/contact", kit.RateLimit(s.contactLimiter)(http.HandlerFunc(s.submitPublicContact)))
	mux.HandleFunc("GET /api/v1/public/unsubscribe", s.unsubscribePage)
	mux.HandleFunc("POST /api/v1/public/unsubscribe", s.unsubscribeAPI)
	mux.HandleFunc("GET /t/open/{token}", s.trackOpen)
	mux.HandleFunc("GET /t/click/{token}", s.trackClick)

	protect := func(handler http.HandlerFunc, roles ...string) http.Handler {
		var next http.Handler = handler
		if len(roles) > 0 {
			next = auth.RequireRoles(roles...)(next)
		}
		// Order matters: tokens middleware runs first (validates the JWT and
		// stores claims), then the FK self-heal sees those claims, then roles.
		next = s.ensureActorMiddleware(next)
		return s.tokens.Middleware(next)
	}
	audienceManagers := []string{auth.RoleOwner, auth.RoleAdmin, auth.RoleManager}
	campaignEditors := []string{auth.RoleOwner, auth.RoleAdmin, auth.RoleManager, auth.RoleAuthor}
	campaignManagers := []string{auth.RoleOwner, auth.RoleAdmin, auth.RoleManager}
	domainManagers := []string{auth.RoleOwner, auth.RoleAdmin}
	transactionalManagers := []string{auth.RoleOwner, auth.RoleAdmin}

	mux.Handle("POST /api/v1/transactional/messages",
		s.transactionalKeyAuth("send")(http.HandlerFunc(s.sendTransactionalMessage)))
	mux.Handle("GET /api/v1/transactional/messages",
		s.transactionalKeyAuth("read")(http.HandlerFunc(s.listTransactionalMessages)))
	mux.Handle("GET /api/v1/transactional/messages/{id}",
		s.transactionalKeyAuth("read")(http.HandlerFunc(s.getTransactionalMessage)))
	mux.Handle("GET /api/v1/transactional/dashboard/messages",
		protect(s.listTransactionalMessages, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/dashboard/messages/{id}",
		protect(s.getTransactionalMessage, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/usage",
		protect(s.getTransactionalUsage, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/templates",
		protect(s.listTransactionalTemplates, transactionalManagers...))
	mux.Handle("POST /api/v1/transactional/templates",
		protect(s.createTransactionalTemplate, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/templates/{id}",
		protect(s.getTransactionalTemplate, transactionalManagers...))
	mux.Handle("PATCH /api/v1/transactional/templates/{id}",
		protect(s.updateTransactionalTemplate, transactionalManagers...))
	mux.Handle("DELETE /api/v1/transactional/templates/{id}",
		protect(s.deleteTransactionalTemplate, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/settings",
		protect(s.getTransactionalSettings, transactionalManagers...))
	mux.Handle("PUT /api/v1/transactional/settings",
		protect(s.updateTransactionalSettings, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/api-keys",
		protect(s.listTransactionalAPIKeys, transactionalManagers...))
	mux.Handle("POST /api/v1/transactional/api-keys",
		protect(s.createTransactionalAPIKey, transactionalManagers...))
	mux.Handle("POST /api/v1/transactional/api-keys/{id}/rotate",
		protect(s.rotateTransactionalAPIKey, transactionalManagers...))
	mux.Handle("DELETE /api/v1/transactional/api-keys/{id}",
		protect(s.revokeTransactionalAPIKey, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/smtp-credentials",
		protect(s.listTransactionalSMTPCredentials, transactionalManagers...))
	mux.Handle("POST /api/v1/transactional/smtp-credentials",
		protect(s.createTransactionalSMTPCredential, transactionalManagers...))
	mux.Handle("DELETE /api/v1/transactional/smtp-credentials/{id}",
		protect(s.revokeTransactionalSMTPCredential, transactionalManagers...))
	mux.Handle("GET /api/v1/transactional/webhooks",
		protect(s.listTransactionalWebhooks, transactionalManagers...))
	mux.Handle("POST /api/v1/transactional/webhooks",
		protect(s.createTransactionalWebhook, transactionalManagers...))
	mux.Handle("PUT /api/v1/transactional/webhooks/{id}",
		protect(s.updateTransactionalWebhook, transactionalManagers...))
	mux.Handle("POST /api/v1/transactional/webhooks/{id}/rotate-secret",
		protect(s.rotateTransactionalWebhookSecret, transactionalManagers...))
	mux.Handle("DELETE /api/v1/transactional/webhooks/{id}",
		protect(s.deleteTransactionalWebhook, transactionalManagers...))

	mux.Handle("GET /api/v1/auth/me", protect(s.me))

	mux.Handle("GET /api/v1/contacts", protect(s.listContacts))
	mux.Handle("POST /api/v1/contacts", protect(s.createContact, audienceManagers...))
	mux.Handle("POST /api/v1/contacts/bulk", protect(s.bulkContactAction, audienceManagers...))
	mux.Handle("POST /api/v1/contacts/import", protect(s.importContacts, audienceManagers...))
	mux.Handle("GET /api/v1/contact-imports/{id}", protect(s.getContactImport))
	mux.Handle("GET /api/v1/contacts/export", protect(s.exportContacts))
	mux.Handle("GET /api/v1/contacts/{id}", protect(s.getContact))
	mux.Handle("PATCH /api/v1/contacts/{id}", protect(s.updateContact, audienceManagers...))
	mux.Handle("DELETE /api/v1/contacts/{id}", protect(s.deleteContact, audienceManagers...))

	mux.Handle("GET /api/v1/lists", protect(s.listAudienceLists))
	mux.Handle("POST /api/v1/lists", protect(s.createAudienceList, audienceManagers...))
	mux.Handle("GET /api/v1/lists/{id}", protect(s.getAudienceList))
	mux.Handle("PATCH /api/v1/lists/{id}", protect(s.updateAudienceList, audienceManagers...))
	mux.Handle("GET /api/v1/lists/{id}/contacts", protect(s.listAudienceListContacts))
	mux.Handle("POST /api/v1/lists/{id}/contacts", protect(s.addAudienceListContacts, audienceManagers...))
	mux.Handle("DELETE /api/v1/lists/{id}/contacts/{contactID}", protect(s.removeAudienceListContact, audienceManagers...))
	mux.Handle("GET /api/v1/lists/{id}/contacts/export", protect(s.exportAudienceListContacts))
	mux.Handle("DELETE /api/v1/lists/{id}", protect(s.deleteAudienceList, audienceManagers...))
	mux.Handle("GET /api/v1/tags", protect(s.listTags))
	mux.Handle("POST /api/v1/tags", protect(s.createTag, audienceManagers...))
	mux.Handle("PATCH /api/v1/tags/{id}", protect(s.updateTag, audienceManagers...))
	mux.Handle("DELETE /api/v1/tags/{id}", protect(s.deleteTag, audienceManagers...))
	mux.Handle("GET /api/v1/contacts/{id}/tags", protect(s.listContactTags))
	mux.Handle("POST /api/v1/contacts/tags", protect(s.bulkAssignContactTag, audienceManagers...))
	mux.Handle("POST /api/v1/contacts/{id}/tags/{tagID}", protect(s.assignContactTag, audienceManagers...))
	mux.Handle("DELETE /api/v1/contacts/{id}/tags/{tagID}", protect(s.unassignContactTag, audienceManagers...))
	mux.Handle("GET /api/v1/segments", protect(s.listSegments))
	mux.Handle("POST /api/v1/segments", protect(s.createSegment, audienceManagers...))
	mux.Handle("POST /api/v1/segments/preview", protect(s.previewSegment))
	mux.Handle("GET /api/v1/segments/{id}/contacts", protect(s.listSegmentContacts))
	// Forms module (protected).
	mux.Handle("GET /api/v1/forms", protect(s.listForms))
	mux.Handle("POST /api/v1/forms", protect(s.createForm, audienceManagers...))
	mux.Handle("GET /api/v1/forms/{id}", protect(s.getForm))
	mux.Handle("PATCH /api/v1/forms/{id}", protect(s.updateForm, audienceManagers...))
	mux.Handle("DELETE /api/v1/forms/{id}", protect(s.deleteForm, audienceManagers...))
	mux.Handle("POST /api/v1/forms/{id}/publish", protect(s.publishForm, audienceManagers...))
	mux.Handle("POST /api/v1/forms/{id}/unpublish", protect(s.unpublishForm, audienceManagers...))
	mux.Handle("GET /api/v1/forms/{id}/submissions", protect(s.listFormSubmissions))
	mux.HandleFunc("GET /api/v1/public/forms/{slug}", s.publicForm)
	mux.HandleFunc("POST /api/v1/public/forms/{slug}/submit", s.submitPublicForm)
	mux.HandleFunc("GET /api/v1/public/forms/{slug}/confirm", s.confirmPublicForm)

	mux.Handle("DELETE /api/v1/segments/{id}", protect(s.deleteSegment, audienceManagers...))
	mux.Handle("GET /api/v1/templates", protect(s.listTemplates))
	mux.Handle("POST /api/v1/templates", protect(s.createTemplate, campaignEditors...))
	mux.Handle("GET /api/v1/templates/{id}", protect(s.getTemplate))
	mux.Handle("PATCH /api/v1/templates/{id}", protect(s.updateTemplate, campaignEditors...))
	mux.Handle("DELETE /api/v1/templates/{id}", protect(s.deleteTemplate, campaignManagers...))
	mux.Handle("POST /api/v1/templates/preview", protect(s.previewTemplate, campaignEditors...))
	mux.Handle("POST /api/v1/templates/{id}/test", protect(s.sendTemplateTestEmail, campaignEditors...))
	mux.Handle("POST /api/v1/assets", protect(s.uploadEmailAsset, campaignEditors...))
	mux.Handle("POST /api/v1/assets/import", protect(s.importRemoteEmailAsset, campaignEditors...))
	mux.HandleFunc("GET /api/v1/public/assets/{id}", s.getPublicEmailAsset)
	mux.Handle("GET /api/v1/sender-profile", protect(s.getSenderProfile))
	mux.Handle("PUT /api/v1/sender-profile", protect(s.putSenderProfile, audienceManagers...))
	mux.Handle("GET /api/v1/sender-identities", protect(s.listSenderIdentities))
	mux.Handle("POST /api/v1/sender-identities", protect(s.createSenderIdentity, audienceManagers...))
	mux.Handle("PATCH /api/v1/sender-identities/{id}", protect(s.updateSenderIdentity, audienceManagers...))
	mux.Handle("POST /api/v1/sender-identities/{id}/default", protect(s.setDefaultSenderIdentity, audienceManagers...))
	mux.Handle("DELETE /api/v1/sender-identities/{id}", protect(s.deleteSenderIdentity, audienceManagers...))

	mux.Handle("GET /api/v1/automations", protect(s.listAutomations))
	mux.Handle("POST /api/v1/automations", protect(s.createAutomation, campaignEditors...))
	mux.Handle("GET /api/v1/automations/{id}", protect(s.getAutomation))
	mux.Handle("PATCH /api/v1/automations/{id}", protect(s.updateAutomation, campaignEditors...))
	mux.Handle("DELETE /api/v1/automations/{id}", protect(s.deleteAutomation, campaignManagers...))
	mux.Handle("GET /api/v1/automations/{id}/executions", protect(s.listAutomationExecutions))
	mux.Handle("POST /api/v1/automations/{id}/trigger", protect(s.triggerAutomation, campaignEditors...))
	mux.Handle("POST /api/v1/automations/{id}/activate", protect(s.activateAutomation, campaignManagers...))
	mux.Handle("POST /api/v1/automations/{id}/pause", protect(s.pauseAutomation, campaignManagers...))
	mux.Handle("POST /api/v1/automations/process-due", protect(s.processDueAutomations, campaignManagers...))

	mux.Handle("GET /api/v1/campaigns", protect(s.listCampaigns))
	mux.Handle("POST /api/v1/campaigns", protect(s.createCampaign, campaignEditors...))
	mux.Handle("GET /api/v1/campaigns/{id}", protect(s.getCampaign))
	mux.Handle("PATCH /api/v1/campaigns/{id}", protect(s.updateCampaign, campaignEditors...))
	mux.Handle("DELETE /api/v1/campaigns/{id}", protect(s.deleteCampaign, campaignManagers...))
	mux.Handle("POST /api/v1/campaigns/{id}/validate", protect(s.validateCampaign, campaignEditors...))
	mux.Handle("GET /api/v1/campaigns/{id}/preflight", protect(s.campaignPreflight))
	mux.Handle("POST /api/v1/campaigns/{id}/schedule", protect(s.scheduleCampaign, campaignManagers...))
	mux.Handle("POST /api/v1/campaigns/{id}/send", protect(s.sendCampaign, campaignManagers...))
	mux.Handle("POST /api/v1/campaigns/{id}/pause", protect(s.pauseCampaign, campaignManagers...))
	mux.Handle("POST /api/v1/campaigns/{id}/resume", protect(s.resumeCampaign, campaignManagers...))
	mux.Handle("POST /api/v1/campaigns/{id}/cancel", protect(s.cancelCampaign, campaignManagers...))
	mux.Handle("POST /api/v1/campaigns/{id}/retry-failed", protect(s.retryFailedCampaignRecipients, auth.RoleOwner, auth.RoleAdmin))
	mux.Handle("POST /api/v1/campaigns/{id}/resend-undelivered", protect(s.resendUndeliveredCampaign, auth.RoleOwner, auth.RoleAdmin))

	mux.Handle("GET /api/v1/domains", protect(s.listDomains))
	mux.Handle("POST /api/v1/domains", protect(s.createDomain, domainManagers...))
	mux.Handle("GET /api/v1/domains/{id}/quotas", protect(s.getCustomerDomainQuotas))
	mux.Handle("POST /api/v1/domains/{id}/quota-requests", protect(s.createCustomerQuotaRequest, domainManagers...))
	mux.Handle("DELETE /api/v1/domains/{id}", protect(s.deleteDomain, domainManagers...))
	mux.Handle("PUT /api/v1/domains/{id}/transactional", protect(s.setDomainTransactionalEnabled, domainManagers...))
	mux.Handle("GET /api/v1/domains/{id}/dkim-private-key", protect(s.downloadDomainDKIMPrivateKey, domainManagers...))
	mux.Handle("POST /api/v1/domains/{id}/dkim/rotate", protect(s.rotateDomainDKIMKey, domainManagers...))
	mux.Handle("POST /api/v1/domains/{id}/verify", protect(s.verifyDomain, domainManagers...))
	mux.Handle("POST /api/v1/domains/{id}/providers/{provider}", protect(s.configureDomainProvider, domainManagers...))
	mux.Handle("POST /api/v1/domains/{id}/providers/{provider}/verify", protect(s.verifyDomainProvider, domainManagers...))
	mux.Handle("PUT /api/v1/domains/{id}/warmup-profile", protect(s.updateDomainWarmupProfile, domainManagers...))
	mux.Handle("GET /api/v1/domains/{id}/dns-records", protect(s.domainDNSRecords))

	// Dead-letter queue and suppression management (protected).
	mux.Handle("GET /api/v1/delivery/dead-letter", protect(s.delivery.listDeadLetter, audienceManagers...))
	mux.Handle("POST /api/v1/delivery/dead-letter/{id}/replay", protect(s.delivery.replayDeadLetter, campaignManagers...))
	mux.Handle("GET /api/v1/suppressions", protect(s.delivery.listSuppressions, audienceManagers...))
	mux.Handle("POST /api/v1/suppressions", protect(s.delivery.createSuppression, audienceManagers...))
	mux.Handle("DELETE /api/v1/suppressions/{email}", protect(s.delivery.deleteSuppression, audienceManagers...))

	// Inbound bounce / feedback-loop webhooks (HMAC-secured, idempotent).
	mux.Handle("POST /api/v1/webhooks/bounce", s.delivery.requireWebhookAuth(s.delivery.bounceWebhook))
	mux.Handle("POST /api/v1/webhooks/complaint", s.delivery.requireWebhookAuth(s.delivery.complaintWebhook))
	mux.Handle("POST /api/v1/webhooks/stalwart-feedback", s.delivery.requireWebhookSignature(s.delivery.stalwartFeedbackWebhook))
	mux.HandleFunc("POST /api/v1/webhooks/stalwart-events", s.delivery.stalwartEventsWebhook)
	mux.HandleFunc("POST /api/v1/webhooks/kumomta-events", s.delivery.kumoEventsWebhook)

	mux.Handle("GET /api/v1/analytics/overview", protect(s.analyticsOverview))
	mux.Handle("GET /api/v1/analytics/campaigns/{id}", protect(s.campaignReport))
	mux.Handle("GET /api/v1/campaigns/{id}/health", protect(s.campaignHealth))
	mux.Handle("GET /api/v1/campaigns/{id}/recipients", protect(s.listCampaignRecipients))
	mux.Handle("GET /api/v1/campaigns/{id}/recipients/{recipientId}/activity", protect(s.getCampaignRecipientActivity))
	mux.Handle("GET /api/v1/campaigns/{id}/recipients/{recipientId}/journey", protect(s.getCampaignRecipientJourney))
	mux.Handle("GET /api/v1/campaigns/{id}/journey/events/export", protect(s.exportCampaignJourneyEvents))
	mux.Handle("GET /api/v1/campaigns/{id}/recipients/export", protect(s.exportCampaignRecipients))
	mux.Handle("GET /api/v1/delivery/egress-health", protect(s.getDeliveryEgressHealth))

	mux.Handle("GET /api/v1/api-keys", protect(s.listAPIKeys, auth.RoleOwner, auth.RoleAdmin))
	mux.Handle("POST /api/v1/api-keys", protect(s.createAPIKey, auth.RoleOwner, auth.RoleAdmin))
	mux.Handle("DELETE /api/v1/api-keys/{id}", protect(s.deleteAPIKey, auth.RoleOwner, auth.RoleAdmin))

	return httpx.Chain(
		mux,
		httpx.RequestID,
		httpx.Recover(s.logger),
		httpx.AccessLog(s.logger),
		httpx.CORS(s.cfg.CORSOrigins),
		observability.HTTPMiddleware,
	)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.pool.Ping(ctx); err != nil {
		httpx.Error(w, http.StatusServiceUnavailable, "not_ready", "The database is unavailable.")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) claims(r *http.Request) *auth.Claims {
	claims, _ := auth.FromContext(r.Context())
	return claims
}

func (s *Server) organizationID(r *http.Request) string {
	return s.claims(r).OrganizationID
}

func pagination(r *http.Request) (limit, offset int) {
	limit = 50
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}

	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			offset = n
		}
	}
	return limit, offset
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func isCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func nullIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

type paginationResponse struct {
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

type listResponse[T any] struct {
	Data       []T                `json:"data"`
	Pagination paginationResponse `json:"pagination"`
}
