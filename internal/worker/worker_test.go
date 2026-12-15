package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/khayode/email-platform/internal/campaigns"
	"github.com/khayode/email-platform/internal/config"
	"github.com/khayode/email-platform/internal/delivery"
	"golang.org/x/time/rate"
)

func TestBackoff(t *testing.T) {
	tests := []struct {
		name     string
		attempt  int
		expected time.Duration
	}{
		{name: "attempt 1", attempt: 1, expected: 1 * time.Minute},
		{name: "attempt 2", attempt: 2, expected: 2 * time.Minute},
		{name: "attempt 3", attempt: 3, expected: 4 * time.Minute},
		{name: "attempt 4", attempt: 4, expected: 8 * time.Minute},
		{name: "attempt 5", attempt: 5, expected: 16 * time.Minute},
		{name: "attempt 0 treated as 1", attempt: 0, expected: 1 * time.Minute},
		{name: "attempt 8 capped", attempt: 8, expected: 128 * time.Minute},
		{name: "attempt 9", attempt: 9, expected: 4*time.Hour + 16*time.Minute},
		{name: "attempt 10 max 6h", attempt: 10, expected: 6 * time.Hour},
		{name: "attempt 14 max 6h", attempt: 14, expected: 6 * time.Hour},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := backoff(test.attempt); got != test.expected {
				t.Fatalf("backoff(%d) = %v, want %v", test.attempt, got, test.expected)
			}
		})
	}
}

func TestIsTerminalJobStatus(t *testing.T) {
	terminal := []string{"submitted", "accepted", "bounced", "complained", "unsubscribed", "failed", "cancelled"}
	nonTerminal := []string{"queued", "processing", "deferred"}

	for _, status := range terminal {
		if !isTerminalJobStatus(status) {
			t.Fatalf("isTerminalJobStatus(%q) = false, want true", status)
		}
	}
	for _, status := range nonTerminal {
		if isTerminalJobStatus(status) {
			t.Fatalf("isTerminalJobStatus(%q) = true, want false", status)
		}
	}
}

func TestEgressGateUsesConfiguredDeliveryFamily(t *testing.T) {
	if egressStatusBlocks("kumomta", "degraded", "ok") {
		t.Fatal("KumoMTA gate blocked while its primary IPv4 path is healthy")
	}
	if !egressStatusBlocks("kumomta", "ok", "blocked") {
		t.Fatal("KumoMTA gate did not block when its primary IPv4 path was blocked")
	}
	if egressStatusBlocks("stalwart", "degraded", "blocked") {
		t.Fatal("Stalwart gate blocked when IPv4 remained available")
	}
	if !egressStatusBlocks("stalwart", "blocked", "blocked") {
		t.Fatal("Stalwart gate did not block when both families were blocked")
	}
}

func TestKumoEgressTargetClassificationIsProviderScoped(t *testing.T) {
	tests := map[string]string{
		"person@gmail.com":      "gmail",
		"person@googlemail.com": "gmail",
		"person@yahoo.com":      "yahoo",
		"person@yahoo.com.au":   "yahoo",
		"person@sub.ymail.com":  "yahoo",
		"person@aol.com":        "yahoo",
		"person@outlook.com":    "outlook",
		"person@outlook.de":     "outlook",
		"person@hotmail.co.uk":  "outlook",
		"person@live.com":       "outlook",
		"person@company.test":   "generic",
	}
	for email, want := range tests {
		if got := egressTargetForEmail(email); got != want {
			t.Errorf("egressTargetForEmail(%q) = %q, want %q", email, got, want)
		}
	}
}

func TestKumoBlockedProviderDoesNotBlockOtherProvider(t *testing.T) {
	now := time.Now()
	interval := 15 * time.Minute
	yahooBlocked := egressTargetIsFreshAndBlocked("blocked", now, now, interval)
	gmailBlocked := egressTargetIsFreshAndBlocked("ok", now, now, interval)
	if !yahooBlocked || gmailBlocked {
		t.Fatalf("provider health: Yahoo blocked=%v Gmail blocked=%v; want true and false", yahooBlocked, gmailBlocked)
	}
	if egressTargetIsFreshAndBlocked("blocked", now.Add(-46*time.Minute), now, interval) {
		t.Fatal("stale provider block should fail open")
	}
}

func TestKumoCampaignRequiresDKIMBeforeInjection(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "dkim_data.toml")
	configText := "[domain.\"news.example.test\"]\nselector = \"mail\"\nheaders = [\"From\", \"To\"]\n"
	if err := os.WriteFile(configPath, []byte(configText), 0600); err != nil {
		t.Fatalf("write KumoMTA DKIM selector config: %v", err)
	}

	err := requireDKIMForCampaignTransport("kumomta", "news@example.test", nil, configPath)
	if err == nil || !delivery.IsTerminal(err) || !strings.Contains(err.Error(), "news@example.test") {
		t.Fatalf("KumoMTA DKIM pre-check error = %v, want terminal error naming sender", err)
	}
	config := &delivery.DKIMConfig{Domain: "news.example.test", Selector: "mail"}
	if err := requireDKIMForCampaignTransport("kumomta", "news@example.test", config, configPath); err != nil {
		t.Fatalf("KumoMTA DKIM pre-check rejected configured domain: %v", err)
	}
	if err := requireDKIMForCampaignTransport("kumomta", "news@example.test", &delivery.DKIMConfig{
		Domain: "other.example.test", Selector: "mail",
	}, configPath); err == nil || !delivery.IsTerminal(err) {
		t.Fatalf("KumoMTA DKIM pre-check error = %v, want terminal error for missing TOML domain", err)
	}
	if err := requireDKIMForCampaignTransport("stalwart", "news@example.test", nil, ""); err != nil {
		t.Fatalf("Stalwart should retain optional DKIM behavior, got %v", err)
	}
}

func TestValidateKumoDKIMConfigRequiresSelectorAndHeadersForEveryDomain(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "missing selector",
			text: "[domain.\"one.example.test\"]\nheaders = [\"From\"]\n",
			want: "one.example.test",
		},
		{
			name: "later domain missing headers",
			text: "[domain.\"one.example.test\"]\nselector = \"mail\"\nheaders = [\"From\"]\n" +
				"[domain.\"two.example.test\"]\nselector = \"mail2\"\n",
			want: "two.example.test",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "dkim_data.toml")
			if err := os.WriteFile(configPath, []byte(test.text), 0600); err != nil {
				t.Fatalf("write KumoMTA DKIM config: %v", err)
			}
			if err := ValidateKumoDKIMConfig(configPath); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateKumoDKIMConfig() error = %v, want an error naming %q", err, test.want)
			}
		})
	}
}

func TestDomainOf(t *testing.T) {
	tests := []struct {
		name     string
		email    string
		expected string
	}{
		{name: "simple", email: "user@example.com", expected: "example.com"},
		{name: "subdomain", email: "user@mail.example.com", expected: "mail.example.com"},
		{name: "no at sign", email: "userexample.com", expected: ""},
		{name: "empty", email: "", expected: ""},
		{name: "at only", email: "@", expected: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := domainOf(test.email); got != test.expected {
				t.Fatalf("domainOf(%q) = %q, want %q", test.email, got, test.expected)
			}
		})
	}
}

func TestPersonalizationData(t *testing.T) {
	row := &jobRow{
		FirstName:    "John",
		LastName:     "Doe",
		Email:        "john@example.com",
		Organization: "Acme",
		CustomFields: []byte(`{"company":"Acme Corp","country":"US"}`),
	}

	data := personalizationData(row, "https://example.test/unsubscribe?token=abc")

	if data["first_name"] != "John" {
		t.Fatalf("first_name = %q, want %q", data["first_name"], "John")
	}
	if data["last_name"] != "Doe" {
		t.Fatalf("last_name = %q, want %q", data["last_name"], "Doe")
	}
	if data["email"] != "john@example.com" {
		t.Fatalf("email = %q, want %q", data["email"], "john@example.com")
	}
	if data["organization"] != "Acme" {
		t.Fatalf("organization = %q, want %q", data["organization"], "Acme")
	}
	if data["custom.company"] != "Acme Corp" {
		t.Fatalf("custom.company = %q, want %q", data["custom.company"], "Acme Corp")
	}
	if data["country"] != "US" {
		t.Fatalf("country = %q, want %q", data["country"], "US")
	}
	if data["company"] != "Acme Corp" {
		t.Fatalf("company = %q, want %q", data["company"], "Acme Corp")
	}
	if data["unsubscribe_url"] != "https://example.test/unsubscribe?token=abc" {
		t.Fatalf("unsubscribe_url = %q, want %q", data["unsubscribe_url"], "https://example.test/unsubscribe?token=abc")
	}
}

func TestPersonalizationDataInvalidJSON(t *testing.T) {
	row := &jobRow{
		FirstName:    "Jane",
		LastName:     "Smith",
		Email:        "jane@example.com",
		Organization: "Test",
		CustomFields: []byte(`not valid json`),
	}

	data := personalizationData(row, "")

	if data["first_name"] != "Jane" {
		t.Fatalf("first_name = %q, want %q", data["first_name"], "Jane")
	}
	if data["custom.company"] != "" {
		t.Fatalf("custom.company should be empty for invalid JSON, got %q", data["custom.company"])
	}
}

func TestPersonalizationDataEmptyCustomFields(t *testing.T) {
	row := &jobRow{
		FirstName:    "Bob",
		Email:        "bob@example.com",
		Organization: "Org",
		CustomFields: []byte(`{}`),
	}

	data := personalizationData(row, "")

	if data["first_name"] != "Bob" {
		t.Fatalf("first_name = %q, want %q", data["first_name"], "Bob")
	}
	if len(data) != 5 {
		t.Fatalf("expected 5 keys, got %d: %v", len(data), data)
	}
}

func TestTruncateError(t *testing.T) {
	if truncateError(nil) != "" {
		t.Fatal("truncateError(nil) should return empty string")
	}

	longErr := errorString(strings.Repeat("x", 2000))
	if got := truncateError(longErr); len(got) != 1000 {
		t.Fatalf("truncateError(long) length = %d, want 1000", len(got))
	}

	shortErr := errorString("short error")
	if got := truncateError(shortErr); got != "short error" {
		t.Fatalf("truncateError(short) = %q, want %q", got, "short error")
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

func TestMarshalJobPayload(t *testing.T) {
	job := campaigns.JobPayload{
		JobID:          "job-1",
		OrganizationID: "org-1",
		CampaignID:     "camp-1",
		ContactID:      "contact-1",
	}
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	expected := `{"job_id":"job-1","organization_id":"org-1","campaign_id":"camp-1","contact_id":"contact-1"}`
	if string(data) != expected {
		t.Fatalf("json.Marshal() = %q, want %q", string(data), expected)
	}
}

func TestAppendBeforeBodyClose(t *testing.T) {
	doc := "<html><body><p>content</p></body></html>"
	fragment := `<img src="track.gif">`
	result := appendBeforeBodyClose(doc, fragment)

	if !strings.Contains(result, `<img src="track.gif"></body>`) {
		t.Fatalf("appendBeforeBodyClose() did not insert before </body>: %q", result)
	}

	noBody := "<html><p>no body tag</p></html>"
	result2 := appendBeforeBodyClose(noBody, fragment)
	if !strings.HasSuffix(result2, fragment) {
		t.Fatalf("appendBeforeBodyClose() should append fragment when no </body>: %q", result2)
	}
}

func TestAppendBeforeBodyClosePlacesTrackingPixelBeforeComplianceFooter(t *testing.T) {
	document := `<html><body>template content<table data-sendwise-compliance-footer="true"><tr><td>Unsubscribe</td></tr></table></body></html>`
	fragment := `<img src="tracking.gif">`
	result := appendBeforeBodyClose(document, fragment)
	if strings.Index(result, "tracking.gif") > strings.Index(result, `data-sendwise-compliance-footer`) {
		t.Fatalf("tracking pixel was placed after the compliance footer: %s", result)
	}
}

func TestWarmupDailyCap(t *testing.T) {
	tests := []struct {
		name          string
		successfulDay int
		want          int
	}{
		{name: "first successful day", successfulDay: 0, want: 50},
		{name: "second successful day", successfulDay: 1, want: 75},
		{name: "capped", successfulDay: 20, want: 10000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := warmupDailyCap(50, 1.5, 10000, tt.successfulDay); got != tt.want {
				t.Fatalf("warmupDailyCap() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRecipientDomainRateSelection(t *testing.T) {
	w := &Worker{
		cfg: config.Config{
			RecipientDomainDefault: 12,
			RecipientDomainRates:   map[string]int{"gmail.com": 4, "outlook.com": 6},
		},
		recipientRates: make(map[string]*rate.Limiter),
	}
	for domain, want := range map[string]rate.Limit{
		"gmail.com":     4,
		"sub.gmail.com": 4,
		"outlook.com":   6,
		"example.test":  12,
	} {
		if got := w.recipientLimiter(domain).Limit(); got != want {
			t.Errorf("recipientLimiter(%q).Limit() = %v, want %v", domain, got, want)
		}
	}
}
