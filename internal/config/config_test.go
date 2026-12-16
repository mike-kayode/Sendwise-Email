package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadDevelopmentDefaults(t *testing.T) {
	cfg, err := load(configLookup(nil))
	if err != nil {
		t.Fatalf("load development defaults: %v", err)
	}
	if cfg.Env != "development" {
		t.Fatalf("Env = %q, want development", cfg.Env)
	}
	if cfg.JWTSecret == "" {
		t.Fatal("development JWT secret must not be empty")
	}
	if cfg.SendingRate != 20 || cfg.MaxDeliveryAttempts != 5 {
		t.Fatalf("unexpected delivery defaults: rate=%d attempts=%d", cfg.SendingRate, cfg.MaxDeliveryAttempts)
	}
	if cfg.SchedulerInterval != 15*time.Second {
		t.Fatalf("SchedulerInterval = %s, want 15s", cfg.SchedulerInterval)
	}
	if cfg.WarmupStartPerDay != 50 || cfg.WarmupGrowthFactor != 1.5 {
		t.Fatalf("unexpected warm-up defaults: start=%d growth=%v", cfg.WarmupStartPerDay, cfg.WarmupGrowthFactor)
	}
	if cfg.SMTPPoolSize != 10 || cfg.MaxBounceRate != 0.02 || cfg.MaxComplaintRate != 0.0005 {
		t.Fatalf("unexpected delivery feedback defaults: pool=%d bounce=%v complaint=%v",
			cfg.SMTPPoolSize, cfg.MaxBounceRate, cfg.MaxComplaintRate)
	}
	if cfg.RecipientDomainRates["gmail.com"] != 0 || cfg.RecipientDomainDefault != 10 {
		t.Fatalf("unexpected recipient rate defaults: %+v default=%d", cfg.RecipientDomainRates, cfg.RecipientDomainDefault)
	}
	if cfg.TransactionalEnabled || cfg.TransactionalSMTPEnabled {
		t.Fatal("transactional delivery must be disabled by default")
	}
	if cfg.ContactNotifyEmail != "" {
		t.Fatalf("ContactNotifyEmail = %q, want disabled by default", cfg.ContactNotifyEmail)
	}
	if cfg.CampaignTransport != "stalwart" || cfg.KumoMaxConcurrency != 10 {
		t.Fatalf("campaign transport defaults = %q / %d", cfg.CampaignTransport, cfg.KumoMaxConcurrency)
	}
	if cfg.KumoInflightTimeout != 30*time.Minute {
		t.Fatalf("KumoInflightTimeout = %s, want 30m", cfg.KumoInflightTimeout)
	}
	if cfg.KumoInjectRate != 3 {
		t.Fatalf("KumoInjectRate = %d, want 3", cfg.KumoInjectRate)
	}
	if cfg.KumoGlobalMessagesPerMinute != 5 || cfg.KumoDailyVolumeCap != 200 || !cfg.KumoPreferIPv6 {
		t.Fatalf("unexpected KumoMTA safety defaults: rate=%d/day cap=%d/prefer IPv6=%t",
			cfg.KumoGlobalMessagesPerMinute, cfg.KumoDailyVolumeCap, cfg.KumoPreferIPv6)
	}
	if cfg.DeliveryEgressCheckInterval != 15*time.Minute {
		t.Fatalf("DeliveryEgressCheckInterval = %s, want 15m", cfg.DeliveryEgressCheckInterval)
	}
}

func TestLoadEgressProbeConfigDefaultsToFourProviderTargets(t *testing.T) {
	cfg, err := loadEgressProbe(configLookup(nil))
	if err != nil {
		t.Fatalf("load egress probe defaults: %v", err)
	}
	if len(cfg.DeliveryEgressCheckHosts) != 4 {
		t.Fatalf("egress probe hosts = %v; want Gmail, Yahoo, Outlook, and generic targets", cfg.DeliveryEgressCheckHosts)
	}
}

func TestLoadKumoTransportConfiguration(t *testing.T) {
	cfg, err := load(configLookup(map[string]string{
		"CAMPAIGN_TRANSPORT":                 "kumomta",
		"KUMOMTA_INJECT_URL":                 "http://host.docker.internal:8000/api/inject/v1",
		"KUMOMTA_INJECT_TOKEN":               "injection-secret-with-at-least-32-characters",
		"KUMOMTA_MAX_CONCURRENCY":            "6",
		"KUMOMTA_INJECT_RATE":                "4",
		"KUMOMTA_GLOBAL_MESSAGES_PER_MINUTE": "7",
		"KUMOMTA_DAILY_VOLUME_CAP":           "250",
		"KUMOMTA_PREFER_IPV6":                "false",
		"KUMOMTA_IN_FLIGHT_TIMEOUT":          "45m",
	}))
	if err != nil {
		t.Fatalf("load KumoMTA configuration: %v", err)
	}
	if cfg.CampaignTransport != "kumomta" || cfg.KumoInjectToken != "injection-secret-with-at-least-32-characters" ||
		cfg.KumoMaxConcurrency != 6 || cfg.KumoInjectRate != 4 {
		t.Fatalf("KumoMTA configuration = %+v", cfg)
	}
	if cfg.KumoGlobalMessagesPerMinute != 7 || cfg.KumoDailyVolumeCap != 250 || cfg.KumoPreferIPv6 {
		t.Fatalf("KumoMTA safety configuration = rate %d/day cap %d/prefer IPv6 %t",
			cfg.KumoGlobalMessagesPerMinute, cfg.KumoDailyVolumeCap, cfg.KumoPreferIPv6)
	}
	if cfg.KumoInflightTimeout != 45*time.Minute {
		t.Fatalf("KumoInflightTimeout = %s, want 45m", cfg.KumoInflightTimeout)
	}
}

func TestLoadEgressProbeKumoTransportDoesNotRequireInjectionConfiguration(t *testing.T) {
	cfg, err := loadEgressProbe(configLookup(map[string]string{
		"CAMPAIGN_TRANSPORT":          "kumomta",
		"DELIVERY_EGRESS_CHECK_HOSTS": "mx.example.test:25",
		"KUMOMTA_EGRESS_IPV4_SOURCE":  "192.0.2.10",
	}))
	if err != nil {
		t.Fatalf("load KumoMTA probe configuration without injection settings: %v", err)
	}
	if cfg.CampaignTransport != "kumomta" || cfg.KumoEgressIPv4Source != "192.0.2.10" {
		t.Fatalf("probe config = transport %q, IPv4 source %q", cfg.CampaignTransport, cfg.KumoEgressIPv4Source)
	}
	if cfg.KumoInjectURL != "" || cfg.KumoInjectToken != "" || cfg.KumoInjectCAFile != "" {
		t.Fatal("egress probe config unexpectedly loaded KumoMTA injection settings")
	}
}

func TestLoadKumoTransportStillRequiresInjectionConfiguration(t *testing.T) {
	_, err := load(configLookup(map[string]string{
		"CAMPAIGN_TRANSPORT": "kumomta",
	}))
	if err == nil || !strings.Contains(err.Error(), "KUMOMTA_INJECT_URL") {
		t.Fatalf("load accepted KumoMTA without injection configuration, error = %v", err)
	}
}

func TestLoadRejectsInvalidKumoInjectionRate(t *testing.T) {
	_, err := load(configLookup(map[string]string{
		"CAMPAIGN_TRANSPORT":   "kumomta",
		"KUMOMTA_INJECT_URL":   "http://host.docker.internal:8000/api/inject/v1",
		"KUMOMTA_INJECT_TOKEN": "injection-secret-with-at-least-32-characters",
		"KUMOMTA_INJECT_RATE":  "0",
	}))
	if err == nil || !strings.Contains(err.Error(), "KUMOMTA_INJECT_RATE") {
		t.Fatalf("load accepted invalid Kumo injection rate, error = %v", err)
	}
}

func TestLoadRejectsEgressProbeIntervalBelowConnectionBudget(t *testing.T) {
	if _, err := load(configLookup(map[string]string{
		"DELIVERY_EGRESS_CHECK_INTERVAL": "14m",
	})); err == nil {
		t.Fatal("load accepted an egress probe interval shorter than 15m")
	}
}

func TestLoadRejectsIncompleteKumoTransportConfiguration(t *testing.T) {
	tests := []map[string]string{
		{"CAMPAIGN_TRANSPORT": "unknown"},
		{"CAMPAIGN_TRANSPORT": "kumomta"},
		{
			"CAMPAIGN_TRANSPORT":   "kumomta",
			"KUMOMTA_INJECT_URL":   "http://host.docker.internal:8000/not-inject",
			"KUMOMTA_INJECT_TOKEN": "secret",
		},
	}
	for _, values := range tests {
		if _, err := load(configLookup(values)); err == nil {
			t.Fatalf("load accepted invalid campaign transport configuration: %+v", values)
		}
	}
}

func TestLoadContactNotificationAddress(t *testing.T) {
	cfg, err := load(configLookup(map[string]string{"CONTACT_NOTIFY_EMAIL": "support@example.test"}))
	if err != nil {
		t.Fatalf("load contact notification address: %v", err)
	}
	if cfg.ContactNotifyEmail != "support@example.test" {
		t.Fatalf("ContactNotifyEmail = %q", cfg.ContactNotifyEmail)
	}

	if _, err := load(configLookup(map[string]string{"CONTACT_NOTIFY_EMAIL": "not-an-address"})); err == nil {
		t.Fatal("load accepted invalid CONTACT_NOTIFY_EMAIL")
	}
	if cfg.TransactionalRetryHours != 24 || cfg.TransactionalMaxMessageBytes != 10<<20 ||
		cfg.TransactionalMaxBounceRate != 0.05 || cfg.TransactionalMaxComplaintRate != 0.003 {
		t.Fatalf("unexpected transactional defaults: %+v", cfg)
	}
}

func TestLoadRejectsMalformedEnvironmentValues(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "auto migrate boolean", key: "AUTO_MIGRATE", value: "sometimes"},
		{name: "domain verification boolean", key: "REQUIRE_VERIFIED_DOMAIN", value: "enabled"},
		{name: "access token duration", key: "ACCESS_TOKEN_TTL", value: "soon"},
		{name: "sending rate integer", key: "SENDING_RATE_PER_SECOND", value: "fast"},
		{name: "delivery attempts integer", key: "MAX_DELIVERY_ATTEMPTS", value: "many"},
		{name: "scheduler duration", key: "SCHEDULER_INTERVAL", value: "often"},
		{name: "transactional enabled boolean", key: "TRANSACTIONAL_ENABLED", value: "sometimes"},
		{name: "transactional byte limit integer", key: "TRANSACTIONAL_MAX_MESSAGE_BYTES", value: "large"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := load(configLookup(map[string]string{test.key: test.value}))
			if err == nil {
				t.Fatalf("load accepted invalid %s=%q", test.key, test.value)
			}
			if !strings.Contains(err.Error(), test.key) {
				t.Fatalf("error %q does not identify %s", err, test.key)
			}
		})
	}
}

func TestLoadRejectsUnsafeTransactionalConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]string
	}{
		{
			name:   "smtp cannot run while product is disabled",
			values: map[string]string{"TRANSACTIONAL_SMTP_ENABLED": "true"},
		},
		{
			name: "smtp requires an advertised hostname",
			values: map[string]string{
				"TRANSACTIONAL_ENABLED":      "true",
				"TRANSACTIONAL_SMTP_ENABLED": "true",
			},
		},
		{
			name:   "retry duration has a finite bound",
			values: map[string]string{"TRANSACTIONAL_MAX_RETRY_HOURS": "169"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := load(configLookup(test.values)); err == nil {
				t.Fatal("load accepted unsafe transactional configuration")
			}
		})
	}
}

func TestLoadRejectsUnknownEnvironment(t *testing.T) {
	for _, env := range []string{"prod", "PRODUCTION"} {
		t.Run(env, func(t *testing.T) {
			if _, err := load(configLookup(map[string]string{"APP_ENV": env})); err == nil {
				t.Fatalf("load accepted unknown APP_ENV %q", env)
			}
		})
	}
}

func TestLoadRejectsInvalidRuntimeLimits(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{name: "zero sending rate", key: "SENDING_RATE_PER_SECOND", value: "0"},
		{name: "zero platform domain rate", key: "PLATFORM_MAX_DOMAIN_RATE", value: "0"},
		{name: "zero delivery attempts", key: "MAX_DELIVERY_ATTEMPTS", value: "0"},
		{name: "zero scheduler interval", key: "SCHEDULER_INTERVAL", value: "0s"},
		{name: "zero access token ttl", key: "ACCESS_TOKEN_TTL", value: "0s"},
		{name: "warm-up growth below one", key: "WARMUP_GROWTH_FACTOR", value: "0.5"},
		{name: "recipient rate missing default", key: "RECIPIENT_DOMAIN_RATE_LIMITS", value: "gmail.com=4"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := load(configLookup(map[string]string{test.key: test.value}))
			if err == nil {
				t.Fatalf("load accepted invalid %s=%q", test.key, test.value)
			}
		})
	}
}

func TestLoadProductionRequiresSecureConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{
			name: "missing jwt secret",
			mutate: func(values map[string]string) {
				delete(values, "JWT_SECRET")
			},
		},
		{
			name: "placeholder jwt secret",
			mutate: func(values map[string]string) {
				values["JWT_SECRET"] = "change-me-in-production-please-use-a-long-random-value"
			},
		},
		{
			name: "domain checks disabled",
			mutate: func(values map[string]string) {
				values["REQUIRE_VERIFIED_DOMAIN"] = "false"
			},
		},
		{
			name: "missing smtp password",
			mutate: func(values map[string]string) {
				values["SMTP_PASSWORD"] = ""
			},
		},
		{
			name: "missing webhook secret",
			mutate: func(values map[string]string) {
				delete(values, "WEBHOOK_SECRET")
			},
		},
		{
			name: "missing identity session check",
			mutate: func(values map[string]string) {
				delete(values, "IDENTITY_URL")
			},
		},
		{
			name: "long token lifetime",
			mutate: func(values map[string]string) {
				values["ACCESS_TOKEN_TTL"] = "2h"
			},
		},
		{
			name: "smtp relay is mailpit",
			mutate: func(values map[string]string) {
				values["SMTP_ADDR"] = "mailpit:1025"
				values["SMTP_HOST"] = "mailpit"
			},
		},
		{
			name: "smtp relay is localhost",
			mutate: func(values map[string]string) {
				values["SMTP_ADDR"] = "localhost:587"
				values["SMTP_HOST"] = "localhost"
			},
		},
		{
			name: "mail provider is log",
			mutate: func(values map[string]string) {
				values["MAIL_PROVIDER"] = "log"
			},
		},
		{
			name: "unknown mail provider",
			mutate: func(values map[string]string) {
				values["MAIL_PROVIDER"] = "carrier-pigeon"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			values := productionConfig()
			test.mutate(values)
			if _, err := load(configLookup(values)); err == nil {
				t.Fatal("load accepted unsafe production configuration")
			}
		})
	}
}

func TestLoadAcceptsValidProductionConfiguration(t *testing.T) {
	cfg, err := load(configLookup(productionConfig()))
	if err != nil {
		t.Fatalf("load valid production config: %v", err)
	}
	if !cfg.RequireVerifiedDomain {
		t.Fatal("production must require verified domains")
	}
	if cfg.MailProvider != "auto" {
		t.Fatalf("MailProvider = %q, want auto default", cfg.MailProvider)
	}
}

func TestLoadProductionRejectsResendMailProvider(t *testing.T) {
	values := productionConfig()
	values["MAIL_PROVIDER"] = "resend"
	if _, err := load(configLookup(values)); err == nil {
		t.Fatal("load accepted MAIL_PROVIDER=resend; campaigns send through Stalwart only")
	}
}

func TestLoadDevelopmentAllowsDevelopmentMailRelay(t *testing.T) {
	values := map[string]string{
		"MAIL_PROVIDER": "log",
		"SMTP_ADDR":     "mailpit:1025",
		"SMTP_HOST":     "mailpit",
	}
	if _, err := load(configLookup(values)); err != nil {
		t.Fatalf("development load rejected Mailpit/log configuration: %v", err)
	}
}

func TestLoadAppliesProductionRulesToStaging(t *testing.T) {
	values := productionConfig()
	values["APP_ENV"] = "staging"
	if _, err := load(configLookup(values)); err != nil {
		t.Fatalf("load valid staging config: %v", err)
	}
	values["REQUIRE_VERIFIED_DOMAIN"] = "false"
	if _, err := load(configLookup(values)); err == nil {
		t.Fatal("load accepted staging with unverified domains enabled")
	}
}

func TestLoadProductionRequiresStalwartManagementCredentials(t *testing.T) {
	values := productionConfig()
	delete(values, "STALWART_ADMIN_PASSWORD")
	if _, err := load(configLookup(values)); err == nil {
		t.Fatal("load accepted production config without Stalwart management credentials")
	}
}

func productionConfig() map[string]string {
	return map[string]string{
		"APP_ENV":                 "production",
		"JWT_SECRET":              strings.Repeat("a", 48),
		"SMTP_ADDR":               "smtp.example.test:587",
		"BOUNCE_DOMAIN":           "bounces.example.test",
		"SMTP_HOST":               "smtp.example.test",
		"SMTP_USERNAME":           "mailer",
		"SMTP_PASSWORD":           "smtp-secret",
		"IDENTITY_URL":            "http://identity:8080",
		"SERVICE_TOKEN":           "service-token",
		"REQUIRE_VERIFIED_DOMAIN": "true",
		"WEBHOOK_SECRET":          strings.Repeat("b", 32),
		"STALWART_ADMIN_USERNAME": "admin",
		"STALWART_ADMIN_PASSWORD": "stalwart-admin-test-password",
		"STALWART_DOMAIN":         "sendwise.test",
	}
}

func configLookup(values map[string]string) func(string) string {
	return func(key string) string {
		return values[key]
	}
}
