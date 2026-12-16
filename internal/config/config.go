package config

import (
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/khayode/email-platform/internal/kit"
)

type Config struct {
	Env                                string
	HTTPAddr                           string
	WorkerMetricsAddr                  string
	AppBaseURL                         string
	APIBaseURL                         string
	TrackingBaseURL                    string
	DatabaseURL                        string
	RedisURL                           string
	NATSURL                            string
	MigrationsDir                      string
	AutoMigrate                        bool
	JWTSecret                          string
	JWTIssuer                          string
	IdentityURL                        string
	ServiceToken                       string
	AccessTokenTTL                     time.Duration
	SMTPAddr                           string
	SMTPHost                           string
	SMTPUsername                       string
	SMTPPassword                       string
	SMTPPoolSize                       int
	SMTPFrom                           string
	CampaignTransport                  string
	KumoInjectURL                      string
	KumoInjectToken                    string
	KumoInjectCAFile                   string
	KumoDKIMConfigFile                 string
	KumoMaxConcurrency                 int
	KumoInjectRate                     int
	KumoGlobalMessagesPerMinute        int
	KumoDailyVolumeCap                 int
	KumoPreferIPv6                     bool
	KumoInflightTimeout                time.Duration
	BounceDomain                       string
	StalwartManagementURL              string
	StalwartAdminUsername              string
	StalwartAdminPassword              string
	DKIMSelector                       string
	DKIMEncryptionKey                  string
	SPFInclude                         string
	DNSResolverAddr                    string
	DNSResolverTimeout                 time.Duration
	SendingRate                        int
	PlatformMaxDomainRate              int
	MaxDeliveryAttempts                int
	SchedulerInterval                  time.Duration
	MaxMessageAge                      time.Duration
	CampaignDeliveryDeadline           time.Duration
	KumoRetryMaxAge                    time.Duration
	NATSStalePublishTimeout            time.Duration
	DeliveryJourneyReconcileInterval   time.Duration
	DeliveryJourneyStuckAfter          time.Duration
	DeliveryJourneyReconcileBatch      int
	DeliveryJourneyLegacyBounceDomains []string
	DeliveryEgressCheckInterval        time.Duration
	DeliveryEgressCheckTimeout         time.Duration
	DeliveryEgressCheckHosts           []string
	DeliveryEgressGateEnabled          bool
	KumoEgressIPv4Source               string
	KumoEgressIPv6Source               string
	MaxDailyEmails                     int
	WarmupStartPerDay                  int
	WarmupGrowthFactor                 float64
	MaxBounceRate                      float64
	MaxComplaintRate                   float64
	DomainConcurrencyLimit             int
	RecipientDomainRates               map[string]int
	RecipientDomainDefault             int
	CORSOrigins                        []string
	RequireVerifiedDomain              bool
	MailProvider                       string
	PlatformFromEmail                  string
	ContactNotifyEmail                 string
	SuperAdminEmails                   []string
	WebhookSecret                      string
	KumoWebhookSecret                  string
	TransactionalEnabled               bool
	TransactionalSMTPEnabled           bool
	TransactionalSMTPHostname          string
	TransactionalSMTPBindAddress       string
	TransactionalSMTPStartTLSAddr      string
	TransactionalSMTPImplicitAddr      string
	TransactionalSMTPTLSCert           string
	TransactionalSMTPTLSKey            string
	TransactionalRetryHours            int
	TransactionalRequestsPerSecond     int
	TransactionalDailyLimit            int
	TransactionalMonthlyLimit          int
	TransactionalMaxRecipients         int
	TransactionalMaxMessageBytes       int64
	TransactionalWorkerConcurrency     int
	TransactionalSMTPPoolSize          int
	TransactionalMaxBounceRate         float64
	TransactionalMaxComplaintRate      float64
	TransactionalMinimumSampleSize     int
}

func Load() (Config, error) {
	return load(os.Getenv)
}

func LoadEgressProbe() (Config, error) {
	return loadEgressProbe(os.Getenv)
}

func loadEgressProbe(lookup func(string) string) (Config, error) {
	interval, err := getenvDuration(lookup, "DELIVERY_EGRESS_CHECK_INTERVAL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	if interval < 15*time.Minute {
		return Config{}, fmt.Errorf("DELIVERY_EGRESS_CHECK_INTERVAL must be at least 15m to respect the outbound SMTP connection budget")
	}
	timeout, err := getenvDuration(lookup, "DELIVERY_EGRESS_CHECK_TIMEOUT", 5*time.Second)
	if err != nil {
		return Config{}, err
	}
	if timeout <= 0 {
		return Config{}, fmt.Errorf("DELIVERY_EGRESS_CHECK_TIMEOUT must be positive")
	}
	gateEnabled, err := getenvBool(lookup, "DELIVERY_EGRESS_GATE_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	transport := strings.ToLower(strings.TrimSpace(getenv(lookup, "CAMPAIGN_TRANSPORT", "stalwart")))
	if transport != "stalwart" && transport != "kumomta" {
		return Config{}, fmt.Errorf("CAMPAIGN_TRANSPORT must be stalwart or kumomta")
	}
	preferIPv6, err := getenvBool(lookup, "KUMOMTA_PREFER_IPV6", true)
	if err != nil {
		return Config{}, err
	}
	hosts := splitCSV(getenv(lookup, "DELIVERY_EGRESS_CHECK_HOSTS",
		"gmail-smtp-in.l.google.com:25,mta5.am0.yahoodns.net:25,outlook-com.olc.protection.outlook.com:25,mail.protonmail.ch:25"))

	return Config{
		Env:                         getenv(lookup, "APP_ENV", "development"),
		DatabaseURL:                 getenv(lookup, "DATABASE_URL", "postgres://email:email@localhost:5432/email?sslmode=disable"),
		CampaignTransport:           transport,
		DeliveryEgressCheckInterval: interval,
		DeliveryEgressCheckTimeout:  timeout,
		DeliveryEgressCheckHosts:    hosts,
		DeliveryEgressGateEnabled:   gateEnabled,
		KumoEgressIPv4Source:        strings.TrimSpace(getenv(lookup, "KUMOMTA_EGRESS_IPV4_SOURCE", "")),
		KumoEgressIPv6Source:        strings.TrimSpace(getenv(lookup, "KUMOMTA_EGRESS_IPV6_SOURCE", "")),
		KumoPreferIPv6:              preferIPv6,
	}, nil
}

func load(lookup func(string) string) (Config, error) {
	env := getenv(lookup, "APP_ENV", "development")
	switch env {
	case "development", "test", "staging", "production":
	default:
		return Config{}, fmt.Errorf("APP_ENV must be development, test, staging, or production")
	}
	secureEnv := env == "staging" || env == "production"

	autoMigrate, err := getenvBool(lookup, "AUTO_MIGRATE", false)
	if err != nil {
		return Config{}, err
	}
	accessTokenTTL, err := getenvDuration(lookup, "ACCESS_TOKEN_TTL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	sendingRate, err := getenvInt(lookup, "SENDING_RATE_PER_SECOND", 20)
	if err != nil {
		return Config{}, err
	}
	platformMaxDomainRate, err := getenvInt(lookup, "PLATFORM_MAX_DOMAIN_RATE", 1000)
	if err != nil {
		return Config{}, err
	}
	maxDeliveryAttempts, err := getenvInt(lookup, "MAX_DELIVERY_ATTEMPTS", 5)
	if err != nil {
		return Config{}, err
	}
	smtpPoolSize, err := getenvInt(lookup, "SMTP_POOL_SIZE", 10)
	if err != nil {
		return Config{}, err
	}
	schedulerInterval, err := getenvDuration(lookup, "SCHEDULER_INTERVAL", 15*time.Second)
	if err != nil {
		return Config{}, err
	}
	maxMessageAge, err := getenvDuration(lookup, "MAX_MESSAGE_AGE", 48*time.Hour)
	if err != nil {
		return Config{}, err
	}
	campaignDeliveryDeadline, err := getenvDuration(lookup, "CAMPAIGN_DELIVERY_DEADLINE", 12*time.Hour)
	if err != nil {
		return Config{}, err
	}
	kumoRetryMaxAge, err := getenvDuration(lookup, "KUMOMTA_RETRY_MAX_AGE", 72*time.Hour)
	if err != nil {
		return Config{}, err
	}
	natsStalePublishTimeout, err := getenvDuration(lookup, "NATS_STALE_PUBLISH_TIMEOUT", 10*time.Minute)
	if err != nil {
		return Config{}, err
	}
	deliveryJourneyReconcileInterval, err := getenvDuration(lookup, "DELIVERY_JOURNEY_RECONCILE_INTERVAL", time.Minute)
	if err != nil {
		return Config{}, err
	}
	deliveryJourneyStuckAfter, err := getenvDuration(lookup, "DELIVERY_JOURNEY_STUCK_AFTER", 30*time.Minute)
	if err != nil {
		return Config{}, err
	}
	kumoInflightTimeout, err := getenvDuration(lookup, "KUMOMTA_IN_FLIGHT_TIMEOUT", 30*time.Minute)
	if err != nil {
		return Config{}, err
	}
	deliveryJourneyReconcileBatch, err := getenvInt(lookup, "DELIVERY_JOURNEY_RECONCILE_BATCH", 100)
	if err != nil {
		return Config{}, err
	}
	deliveryJourneyLegacyBounceDomains := splitCSV(strings.ToLower(getenv(lookup, "DELIVERY_JOURNEY_LEGACY_BOUNCE_DOMAINS", "")))
	deliveryEgressCheckInterval, err := getenvDuration(lookup, "DELIVERY_EGRESS_CHECK_INTERVAL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	if deliveryEgressCheckInterval < 15*time.Minute {
		return Config{}, fmt.Errorf("DELIVERY_EGRESS_CHECK_INTERVAL must be at least 15m to respect the outbound SMTP connection budget")
	}
	deliveryEgressCheckTimeout, err := getenvDuration(lookup, "DELIVERY_EGRESS_CHECK_TIMEOUT", 5*time.Second)
	if err != nil {
		return Config{}, err
	}
	deliveryEgressCheckHosts := splitCSV(getenv(lookup, "DELIVERY_EGRESS_CHECK_HOSTS", "gmail-smtp-in.l.google.com:25,outlook-com.olc.protection.outlook.com:25,mta5.am0.yahoodns.net:25"))
	deliveryEgressGateEnabled, err := getenvBool(lookup, "DELIVERY_EGRESS_GATE_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	maxDailyEmails, err := getenvInt(lookup, "MAX_DAILY_EMAILS", 10000)
	if err != nil {
		return Config{}, err
	}
	dnsResolverTimeout, err := getenvDuration(lookup, "DNS_RESOLVER_TIMEOUT", 2*time.Second)
	if err != nil {
		return Config{}, err
	}
	maxBounceRate, err := getenvFloat(lookup, "MAX_BOUNCE_RATE", 0.02)
	if err != nil {
		return Config{}, err
	}
	maxComplaintRate, err := getenvFloat(lookup, "MAX_COMPLAINT_RATE", 0.0005)
	if err != nil {
		return Config{}, err
	}
	domainConcurrencyLimit, err := getenvInt(lookup, "DOMAIN_CONCURRENCY_LIMIT", 10)
	if err != nil {
		return Config{}, err
	}
	warmupStartPerDay, err := getenvInt(lookup, "WARMUP_START_PER_DAY", 50)
	if err != nil {
		return Config{}, err
	}
	warmupGrowthFactor, err := getenvFloat(lookup, "WARMUP_GROWTH_FACTOR", 1.5)
	if err != nil {
		return Config{}, err
	}
	recipientDomainRates, recipientDomainDefault, err := parseRecipientDomainRates(
		getenv(lookup, "RECIPIENT_DOMAIN_RATE_LIMITS", "default=10"),
	)
	if err != nil {
		return Config{}, err
	}
	requireVerifiedDomain, err := getenvBool(lookup, "REQUIRE_VERIFIED_DOMAIN", secureEnv)
	if err != nil {
		return Config{}, err
	}
	transactionalEnabled, err := getenvBool(lookup, "TRANSACTIONAL_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	transactionalSMTPEnabled, err := getenvBool(lookup, "TRANSACTIONAL_SMTP_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	transactionalRetryHours, err := getenvInt(lookup, "TRANSACTIONAL_MAX_RETRY_HOURS", 24)
	if err != nil {
		return Config{}, err
	}
	transactionalRequestsPerSecond, err := getenvInt(lookup, "TRANSACTIONAL_REQUESTS_PER_SECOND", 5)
	if err != nil {
		return Config{}, err
	}
	transactionalDailyLimit, err := getenvInt(lookup, "TRANSACTIONAL_DAILY_LIMIT", 1000)
	if err != nil {
		return Config{}, err
	}
	transactionalMonthlyLimit, err := getenvInt(lookup, "TRANSACTIONAL_MONTHLY_LIMIT", 10000)
	if err != nil {
		return Config{}, err
	}
	transactionalMaxRecipients, err := getenvInt(lookup, "TRANSACTIONAL_MAX_RECIPIENTS", 10)
	if err != nil {
		return Config{}, err
	}
	transactionalMaxMessageBytes, err := getenvInt64(lookup, "TRANSACTIONAL_MAX_MESSAGE_BYTES", 10<<20)
	if err != nil {
		return Config{}, err
	}
	transactionalWorkerConcurrency, err := getenvInt(lookup, "TRANSACTIONAL_WORKER_CONCURRENCY", 4)
	if err != nil {
		return Config{}, err
	}
	transactionalSMTPPoolSize, err := getenvInt(lookup, "TRANSACTIONAL_SMTP_POOL_SIZE", 4)
	if err != nil {
		return Config{}, err
	}
	transactionalMaxBounceRate, err := getenvFloat(lookup, "TRANSACTIONAL_MAX_BOUNCE_RATE", 0.05)
	if err != nil {
		return Config{}, err
	}
	transactionalMaxComplaintRate, err := getenvFloat(lookup, "TRANSACTIONAL_MAX_COMPLAINT_RATE", 0.003)
	if err != nil {
		return Config{}, err
	}
	transactionalMinimumSampleSize, err := getenvInt(lookup, "TRANSACTIONAL_MINIMUM_SAMPLE_SIZE", 100)
	if err != nil {
		return Config{}, err
	}
	kumoMaxConcurrency, err := getenvInt(lookup, "KUMOMTA_MAX_CONCURRENCY", 10)
	if err != nil {
		return Config{}, err
	}
	kumoInjectRate, err := getenvInt(lookup, "KUMOMTA_INJECT_RATE", 3)
	if err != nil {
		return Config{}, err
	}
	kumoGlobalMessagesPerMinute, err := getenvInt(lookup, "KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE", 5)
	if err != nil {
		return Config{}, err
	}
	kumoDailyVolumeCap, err := getenvInt(lookup, "KUMOMTA_DAILY_VOLUME_CAP", 200)
	if err != nil {
		return Config{}, err
	}
	kumoPreferIPv6, err := getenvBool(lookup, "KUMOMTA_PREFER_IPV6", true)
	if err != nil {
		return Config{}, err
	}

	superAdminEmails := splitCSV(getenv(lookup, "SUPER_ADMIN_EMAILS", ""))
	webhookSecret := getenv(lookup, "WEBHOOK_SECRET", "")
	platformFromEmail := getenv(lookup, "PLATFORM_FROM_EMAIL", getenv(lookup, "SMTP_FROM", "hello@pipsleague.com"))

	cfg := Config{
		Env:                                env,
		HTTPAddr:                           getenv(lookup, "HTTP_ADDR", ":8080"),
		WorkerMetricsAddr:                  getenv(lookup, "WORKER_METRICS_ADDR", ":9091"),
		AppBaseURL:                         getenv(lookup, "APP_BASE_URL", "http://localhost:3000"),
		APIBaseURL:                         getenv(lookup, "API_BASE_URL", "http://localhost:8080"),
		TrackingBaseURL:                    getenv(lookup, "TRACKING_BASE_URL", "http://localhost:8080"),
		DatabaseURL:                        getenv(lookup, "DATABASE_URL", "postgres://email:email@localhost:5432/email?sslmode=disable"),
		RedisURL:                           getenv(lookup, "REDIS_URL", "redis://localhost:6379/0"),
		NATSURL:                            getenv(lookup, "NATS_URL", "nats://localhost:4222"),
		MigrationsDir:                      getenv(lookup, "MIGRATIONS_DIR", "./migrations"),
		AutoMigrate:                        autoMigrate,
		JWTSecret:                          getenv(lookup, "JWT_SECRET", ""),
		JWTIssuer:                          getenv(lookup, "JWT_ISSUER", "email-platform"),
		IdentityURL:                        strings.TrimRight(getenv(lookup, "IDENTITY_URL", ""), "/"),
		ServiceToken:                       strings.TrimSpace(getenv(lookup, "SERVICE_TOKEN", "")),
		AccessTokenTTL:                     accessTokenTTL,
		SMTPAddr:                           getenv(lookup, "SMTP_ADDR", "localhost:587"),
		SMTPHost:                           getenv(lookup, "SMTP_HOST", "localhost"),
		SMTPUsername:                       getenv(lookup, "SMTP_USERNAME", ""),
		SMTPPassword:                       getenv(lookup, "SMTP_PASSWORD", ""),
		SMTPPoolSize:                       smtpPoolSize,
		SMTPFrom:                           getenv(lookup, "SMTP_FROM", "newsletter@example.com"),
		CampaignTransport:                  strings.ToLower(strings.TrimSpace(getenv(lookup, "CAMPAIGN_TRANSPORT", "stalwart"))),
		KumoInjectURL:                      strings.TrimSpace(getenv(lookup, "KUMOMTA_INJECT_URL", "")),
		KumoInjectToken:                    strings.TrimSpace(getenv(lookup, "KUMOMTA_INJECT_TOKEN", "")),
		KumoInjectCAFile:                   strings.TrimSpace(getenv(lookup, "KUMOMTA_INJECT_CA_FILE", "")),
		KumoDKIMConfigFile:                 strings.TrimSpace(getenv(lookup, "KUMOMTA_DKIM_CONFIG_FILE", "")),
		KumoMaxConcurrency:                 kumoMaxConcurrency,
		KumoInjectRate:                     kumoInjectRate,
		KumoGlobalMessagesPerMinute:        kumoGlobalMessagesPerMinute,
		KumoDailyVolumeCap:                 kumoDailyVolumeCap,
		KumoPreferIPv6:                     kumoPreferIPv6,
		KumoInflightTimeout:                kumoInflightTimeout,
		BounceDomain:                       strings.ToLower(getenv(lookup, "BOUNCE_DOMAIN", "bounces.sendwise.test")),
		StalwartManagementURL:              strings.TrimRight(getenv(lookup, "STALWART_MANAGEMENT_URL", "http://127.0.0.1:8081"), "/"),
		StalwartAdminUsername:              getenv(lookup, "STALWART_ADMIN_USERNAME", ""),
		StalwartAdminPassword:              getenv(lookup, "STALWART_ADMIN_PASSWORD", ""),
		DKIMSelector:                       getenv(lookup, "DKIM_SELECTOR", "mail"),
		DKIMEncryptionKey:                  getenv(lookup, "DKIM_ENCRYPTION_KEY", ""),
		SPFInclude:                         strings.TrimSpace(getenv(lookup, "SPF_INCLUDE", "")),
		DNSResolverAddr:                    getenv(lookup, "DNS_RESOLVER_ADDR", ""),
		DNSResolverTimeout:                 dnsResolverTimeout,
		SendingRate:                        sendingRate,
		PlatformMaxDomainRate:              platformMaxDomainRate,
		MaxDeliveryAttempts:                maxDeliveryAttempts,
		SchedulerInterval:                  schedulerInterval,
		MaxMessageAge:                      maxMessageAge,
		CampaignDeliveryDeadline:           campaignDeliveryDeadline,
		KumoRetryMaxAge:                    kumoRetryMaxAge,
		NATSStalePublishTimeout:            natsStalePublishTimeout,
		DeliveryJourneyReconcileInterval:   deliveryJourneyReconcileInterval,
		DeliveryJourneyStuckAfter:          deliveryJourneyStuckAfter,
		DeliveryJourneyReconcileBatch:      deliveryJourneyReconcileBatch,
		DeliveryJourneyLegacyBounceDomains: deliveryJourneyLegacyBounceDomains,
		DeliveryEgressCheckInterval:        deliveryEgressCheckInterval,
		DeliveryEgressCheckTimeout:         deliveryEgressCheckTimeout,
		DeliveryEgressCheckHosts:           deliveryEgressCheckHosts,
		DeliveryEgressGateEnabled:          deliveryEgressGateEnabled,
		KumoEgressIPv4Source:               strings.TrimSpace(getenv(lookup, "KUMOMTA_EGRESS_IPV4_SOURCE", "")),
		KumoEgressIPv6Source:               strings.TrimSpace(getenv(lookup, "KUMOMTA_EGRESS_IPV6_SOURCE", "")),
		MaxDailyEmails:                     maxDailyEmails,
		WarmupStartPerDay:                  warmupStartPerDay,
		WarmupGrowthFactor:                 warmupGrowthFactor,
		MaxBounceRate:                      maxBounceRate,
		MaxComplaintRate:                   maxComplaintRate,
		DomainConcurrencyLimit:             domainConcurrencyLimit,
		RecipientDomainRates:               recipientDomainRates,
		RecipientDomainDefault:             recipientDomainDefault,
		CORSOrigins:                        splitCSV(getenv(lookup, "CORS_ORIGINS", "http://localhost:3000")),
		RequireVerifiedDomain:              requireVerifiedDomain,
		MailProvider:                       strings.ToLower(strings.TrimSpace(getenv(lookup, "MAIL_PROVIDER", "auto"))),
		PlatformFromEmail:                  platformFromEmail,
		ContactNotifyEmail:                 strings.TrimSpace(getenv(lookup, "CONTACT_NOTIFY_EMAIL", "")),
		SuperAdminEmails:                   superAdminEmails,
		WebhookSecret:                      webhookSecret,
		KumoWebhookSecret:                  getenv(lookup, "KUMOMTA_WEBHOOK_SECRET", webhookSecret),
		TransactionalEnabled:               transactionalEnabled,
		TransactionalSMTPEnabled:           transactionalSMTPEnabled,
		TransactionalSMTPHostname:          strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_HOSTNAME", "")),
		TransactionalSMTPBindAddress:       strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_BIND_ADDRESS", "0.0.0.0")),
		TransactionalSMTPStartTLSAddr:      strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_STARTTLS_ADDR", net.JoinHostPort(strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_BIND_ADDRESS", "0.0.0.0")), "2587"))),
		TransactionalSMTPImplicitAddr:      strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_IMPLICIT_TLS_ADDR", net.JoinHostPort(strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_BIND_ADDRESS", "0.0.0.0")), "2465"))),
		TransactionalSMTPTLSCert:           strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_TLS_CERT", "")),
		TransactionalSMTPTLSKey:            strings.TrimSpace(getenv(lookup, "TRANSACTIONAL_SMTP_TLS_KEY", "")),
		TransactionalRetryHours:            transactionalRetryHours,
		TransactionalRequestsPerSecond:     transactionalRequestsPerSecond,
		TransactionalDailyLimit:            transactionalDailyLimit,
		TransactionalMonthlyLimit:          transactionalMonthlyLimit,
		TransactionalMaxRecipients:         transactionalMaxRecipients,
		TransactionalMaxMessageBytes:       transactionalMaxMessageBytes,
		TransactionalWorkerConcurrency:     transactionalWorkerConcurrency,
		TransactionalSMTPPoolSize:          transactionalSMTPPoolSize,
		TransactionalMaxBounceRate:         transactionalMaxBounceRate,
		TransactionalMaxComplaintRate:      transactionalMaxComplaintRate,
		TransactionalMinimumSampleSize:     transactionalMinimumSampleSize,
	}

	switch cfg.MailProvider {
	case "auto", "smtp", "log":
	default:
		return cfg, fmt.Errorf("MAIL_PROVIDER must be auto, smtp, or log, got %q", cfg.MailProvider)
	}

	switch cfg.CampaignTransport {
	case "stalwart":
	case "kumomta":
		if err := validateKumoInjectURL(cfg.KumoInjectURL); err != nil {
			return cfg, err
		}
		if len(cfg.KumoInjectToken) < 32 {
			return cfg, fmt.Errorf("KUMOMTA_INJECT_TOKEN must contain at least 32 characters when CAMPAIGN_TRANSPORT=kumomta")
		}
		if secureEnv && !strings.HasPrefix(strings.ToLower(cfg.KumoInjectURL), "https://") {
			return cfg, fmt.Errorf("KUMOMTA_INJECT_URL must use HTTPS when CAMPAIGN_TRANSPORT=kumomta in staging or production")
		}
	default:
		return cfg, fmt.Errorf("CAMPAIGN_TRANSPORT must be stalwart or kumomta")
	}
	if cfg.KumoMaxConcurrency < 1 || cfg.KumoMaxConcurrency > 100 {
		return cfg, fmt.Errorf("KUMOMTA_MAX_CONCURRENCY must be between 1 and 100")
	}
	if cfg.KumoInjectRate < 1 || cfg.KumoInjectRate > 100 {
		return cfg, fmt.Errorf("KUMOMTA_INJECT_RATE must be between 1 and 100")
	}
	if cfg.KumoGlobalMessagesPerMinute < 1 || cfg.KumoGlobalMessagesPerMinute > 10000 {
		return cfg, fmt.Errorf("KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE must be between 1 and 10000")
	}
	if cfg.KumoDailyVolumeCap < 1 || cfg.KumoDailyVolumeCap > 10000000 {
		return cfg, fmt.Errorf("KUMOMTA_DAILY_VOLUME_CAP must be between 1 and 10000000")
	}

	if cfg.JWTSecret == "" {
		if secureEnv {
			return cfg, fmt.Errorf("JWT_SECRET is required when APP_ENV is staging or production")
		}
		cfg.JWTSecret = "dev-only-insecure-secret-change-me"
	}
	if len(cfg.JWTSecret) < 16 {
		return cfg, fmt.Errorf("JWT_SECRET must be at least 16 characters")
	}
	if secureEnv {
		if len(cfg.JWTSecret) < 32 || strings.Contains(strings.ToLower(cfg.JWTSecret), "change-me") || strings.Contains(strings.ToLower(cfg.JWTSecret), "insecure") {
			return cfg, fmt.Errorf("JWT_SECRET must be a non-placeholder secret of at least 32 characters in staging or production")
		}
		if cfg.IdentityURL == "" || cfg.ServiceToken == "" {
			return cfg, fmt.Errorf("IDENTITY_URL and SERVICE_TOKEN are required in staging and production for session revocation checks")
		}
		if !cfg.RequireVerifiedDomain {
			return cfg, fmt.Errorf("REQUIRE_VERIFIED_DOMAIN must be true in staging and production")
		}
		// Campaign delivery always uses SMTP, so a secure environment that
		// still points at Mailpit or the loopback interface must fail at
		// startup instead of silently discarding production mail.
		if err := kit.ValidateProductionMail(env, cfg.MailProvider, cfg.SMTPAddr, cfg.SMTPHost); err != nil {
			return cfg, err
		}
		if cfg.SMTPUsername == "" || cfg.SMTPPassword == "" {
			return cfg, fmt.Errorf("SMTP_USERNAME and SMTP_PASSWORD are required in staging and production")
		}
		if cfg.StalwartAdminUsername == "" || cfg.StalwartAdminPassword == "" {
			return cfg, fmt.Errorf("STALWART_ADMIN_USERNAME and STALWART_ADMIN_PASSWORD are required in staging and production")
		}
		if err := validateStalwartManagementURL(cfg.StalwartManagementURL); err != nil {
			return cfg, err
		}
		if cfg.WebhookSecret == "" {
			return cfg, fmt.Errorf("WEBHOOK_SECRET is required in staging and production")
		}
	}
	if cfg.AccessTokenTTL <= 0 || (secureEnv && cfg.AccessTokenTTL > time.Hour) {
		return cfg, fmt.Errorf("ACCESS_TOKEN_TTL must be positive and no longer than 1h in staging and production")
	}
	if cfg.SendingRate < 1 {
		return cfg, fmt.Errorf("SENDING_RATE_PER_SECOND must be at least 1")
	}
	if cfg.PlatformMaxDomainRate < 1 {
		return cfg, fmt.Errorf("PLATFORM_MAX_DOMAIN_RATE must be at least 1")
	}
	if cfg.MaxDeliveryAttempts < 1 {
		return cfg, fmt.Errorf("MAX_DELIVERY_ATTEMPTS must be at least 1")
	}
	if cfg.TransactionalSMTPEnabled && !cfg.TransactionalEnabled {
		return cfg, fmt.Errorf("TRANSACTIONAL_SMTP_ENABLED requires TRANSACTIONAL_ENABLED=true")
	}
	if cfg.TransactionalRetryHours < 1 || cfg.TransactionalRetryHours > 168 {
		return cfg, fmt.Errorf("TRANSACTIONAL_MAX_RETRY_HOURS must be between 1 and 168")
	}
	if cfg.TransactionalRequestsPerSecond < 1 ||
		cfg.TransactionalDailyLimit < 1 ||
		cfg.TransactionalMonthlyLimit < 1 ||
		cfg.TransactionalMaxRecipients < 1 ||
		cfg.TransactionalMaxMessageBytes < 1 ||
		cfg.TransactionalWorkerConcurrency < 1 ||
		cfg.TransactionalWorkerConcurrency > 256 ||
		cfg.TransactionalSMTPPoolSize < 1 ||
		cfg.TransactionalSMTPPoolSize > 256 ||
		cfg.TransactionalMinimumSampleSize < 1 {
		return cfg, fmt.Errorf("transactional limits and concurrency must be positive and within supported bounds")
	}
	if cfg.TransactionalMaxBounceRate < 0 || cfg.TransactionalMaxBounceRate > 1 {
		return cfg, fmt.Errorf("TRANSACTIONAL_MAX_BOUNCE_RATE must be between 0 and 1")
	}
	if cfg.TransactionalMaxComplaintRate < 0 || cfg.TransactionalMaxComplaintRate > 1 {
		return cfg, fmt.Errorf("TRANSACTIONAL_MAX_COMPLAINT_RATE must be between 0 and 1")
	}
	if cfg.TransactionalSMTPEnabled && cfg.TransactionalSMTPHostname == "" {
		return cfg, fmt.Errorf("TRANSACTIONAL_SMTP_HOSTNAME is required when TRANSACTIONAL_SMTP_ENABLED=true")
	}
	if cfg.TransactionalSMTPEnabled {
		if cfg.TransactionalSMTPTLSCert == "" || cfg.TransactionalSMTPTLSKey == "" {
			return cfg, fmt.Errorf("TRANSACTIONAL_SMTP_TLS_CERT and TRANSACTIONAL_SMTP_TLS_KEY are required when TRANSACTIONAL_SMTP_ENABLED=true")
		}
		if _, _, err := net.SplitHostPort(cfg.TransactionalSMTPStartTLSAddr); err != nil {
			return cfg, fmt.Errorf("TRANSACTIONAL_SMTP_STARTTLS_ADDR must be a host:port address")
		}
		if _, _, err := net.SplitHostPort(cfg.TransactionalSMTPImplicitAddr); err != nil {
			return cfg, fmt.Errorf("TRANSACTIONAL_SMTP_IMPLICIT_TLS_ADDR must be a host:port address")
		}
		if cfg.TransactionalSMTPStartTLSAddr == cfg.TransactionalSMTPImplicitAddr {
			return cfg, fmt.Errorf("TRANSACTIONAL_SMTP_STARTTLS_ADDR and TRANSACTIONAL_SMTP_IMPLICIT_TLS_ADDR must differ")
		}
	}
	if cfg.SMTPPoolSize < 1 || cfg.SMTPPoolSize > 256 {
		return cfg, fmt.Errorf("SMTP_POOL_SIZE must be between 1 and 256")
	}
	if cfg.SchedulerInterval <= 0 {
		return cfg, fmt.Errorf("SCHEDULER_INTERVAL must be positive")
	}
	if cfg.MaxMessageAge < 0 {
		return cfg, fmt.Errorf("MAX_MESSAGE_AGE must not be negative")
	}
	if cfg.CampaignDeliveryDeadline <= 0 {
		return cfg, fmt.Errorf("CAMPAIGN_DELIVERY_DEADLINE must be positive")
	}
	if cfg.KumoRetryMaxAge <= 0 {
		return cfg, fmt.Errorf("KUMOMTA_RETRY_MAX_AGE must be positive")
	}
	if cfg.NATSStalePublishTimeout <= 0 {
		return cfg, fmt.Errorf("NATS_STALE_PUBLISH_TIMEOUT must be positive")
	}
	if cfg.DeliveryJourneyReconcileInterval <= 0 || cfg.DeliveryJourneyStuckAfter <= 0 {
		return cfg, fmt.Errorf("delivery journey reconciliation interval and stuck threshold must be positive")
	}
	if cfg.KumoInflightTimeout <= 0 {
		return cfg, fmt.Errorf("KUMOMTA_IN_FLIGHT_TIMEOUT must be positive")
	}
	if cfg.DeliveryJourneyReconcileBatch < 1 || cfg.DeliveryJourneyReconcileBatch > 1000 {
		return cfg, fmt.Errorf("DELIVERY_JOURNEY_RECONCILE_BATCH must be between 1 and 1000")
	}
	if cfg.MaxDailyEmails < 1 {
		return cfg, fmt.Errorf("MAX_DAILY_EMAILS must be at least 1")
	}
	if cfg.WarmupStartPerDay < 1 {
		return cfg, fmt.Errorf("WARMUP_START_PER_DAY must be at least 1")
	}
	if cfg.WarmupGrowthFactor < 1 {
		return cfg, fmt.Errorf("WARMUP_GROWTH_FACTOR must be at least 1")
	}
	if cfg.MaxBounceRate < 0 || cfg.MaxBounceRate > 1 {
		return cfg, fmt.Errorf("MAX_BOUNCE_RATE must be between 0 and 1")
	}
	if cfg.MaxComplaintRate < 0 || cfg.MaxComplaintRate > 1 {
		return cfg, fmt.Errorf("MAX_COMPLAINT_RATE must be between 0 and 1")
	}
	if cfg.DomainConcurrencyLimit < 1 {
		return cfg, fmt.Errorf("DOMAIN_CONCURRENCY_LIMIT must be at least 1")
	}
	if cfg.RecipientDomainDefault < 1 {
		return cfg, fmt.Errorf("RECIPIENT_DOMAIN_RATE_LIMITS must set a positive default rate")
	}
	if host, port, err := net.SplitHostPort(cfg.SMTPAddr); err != nil || host == "" || port == "" {
		return cfg, fmt.Errorf("SMTP_ADDR must be a host:port address")
	}
	if _, err := mail.ParseAddress(cfg.SMTPFrom); err != nil {
		return cfg, fmt.Errorf("SMTP_FROM must be a valid email address")
	}
	if _, err := mail.ParseAddress(cfg.PlatformFromEmail); err != nil {
		return cfg, fmt.Errorf("PLATFORM_FROM_EMAIL must be a valid email address")
	}
	if cfg.ContactNotifyEmail != "" {
		if _, err := mail.ParseAddress(cfg.ContactNotifyEmail); err != nil {
			return cfg, fmt.Errorf("CONTACT_NOTIFY_EMAIL must be a valid email address when set")
		}
	}
	if _, err := mail.ParseAddress("bounces@" + cfg.BounceDomain); err != nil {
		return cfg, fmt.Errorf("BOUNCE_DOMAIN must be a valid domain name")
	}
	if cfg.DNSResolverTimeout <= 0 {
		cfg.DNSResolverTimeout = 2 * time.Second
	}

	return cfg, nil
}

func getenv(lookup func(string) string, key, fallback string) string {
	if v := strings.TrimSpace(lookup(key)); v != "" {
		return v
	}
	return fallback
}

func validateStalwartManagementURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("STALWART_MANAGEMENT_URL must be an HTTP(S) URL without credentials, query, or fragment")
	}
	return nil
}

func validateKumoInjectURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.Path != "/api/inject/v1" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("KUMOMTA_INJECT_URL must be an HTTP(S) URL ending in /api/inject/v1, without credentials, query, or fragment")
	}
	return nil
}

func getenvBool(lookup func(string) string, key string, fallback bool) (bool, error) {
	v := strings.TrimSpace(lookup(key))
	if v == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", key, err)
	}
	return b, nil
}

func getenvInt(lookup func(string) string, key string, fallback int) (int, error) {
	v := strings.TrimSpace(lookup(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return n, nil
}

func getenvInt64(lookup func(string) string, key string, fallback int64) (int64, error) {
	v := strings.TrimSpace(lookup(key))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return n, nil
}

func getenvDuration(lookup func(string) string, key string, fallback time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(lookup(key))
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration: %w", key, err)
	}
	return d, nil
}

func getenvFloat(lookup func(string) string, key string, fallback float64) (float64, error) {
	v := strings.TrimSpace(lookup(key))
	if v == "" {
		return fallback, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be a float: %w", key, err)
	}
	return f, nil
}

func splitCSV(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseRecipientDomainRates(value string) (map[string]int, int, error) {
	rates := make(map[string]int)
	for _, entry := range splitCSV(value) {
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, 0, fmt.Errorf("RECIPIENT_DOMAIN_RATE_LIMITS entries must use domain=messages_per_second")
		}
		domain := strings.ToLower(strings.TrimSpace(parts[0]))
		rate, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || rate < 1 {
			return nil, 0, fmt.Errorf("RECIPIENT_DOMAIN_RATE_LIMITS rate for %s must be a positive integer", domain)
		}
		if domain == "default" {
			rates[domain] = rate
			continue
		}
		if strings.ContainsAny(domain, "/:@ ") {
			return nil, 0, fmt.Errorf("RECIPIENT_DOMAIN_RATE_LIMITS contains invalid domain %q", domain)
		}
		rates[domain] = rate
	}
	defaultRate := rates["default"]
	if defaultRate == 0 {
		return nil, 0, fmt.Errorf("RECIPIENT_DOMAIN_RATE_LIMITS must include default=<messages_per_second>")
	}
	return rates, defaultRate, nil
}
