package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/khayode/email-platform/internal/config"
	"github.com/khayode/email-platform/internal/egressprobe"
	"github.com/khayode/email-platform/internal/observability"
	"github.com/khayode/email-platform/internal/worker"
)

func TestDeliveryEgressHealthPersistReadAndGateFlip(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for delivery egress integration")
	}
	ctx := context.Background()
	orgID := uuid.NewString()
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO organizations (id, name, slug)
		VALUES ($1::uuid, 'Egress integration', $2::text)
	`, orgID, "egress-"+orgID); err != nil {
		t.Fatalf("create organization: %v", err)
	}

	logger := observability.NewLogger("test", "worker")
	w := worker.New(config.Config{DeliveryEgressGateEnabled: true, DeliveryEgressCheckInterval: 5 * time.Minute}, integrationPool, nil, nil, nil, nil, logger)
	server := newIntegrationServer(t)
	server.cfg.DeliveryEgressGateEnabled = true
	token := integrationToken(t, orgID, "owner")

	upsert := func(status string, checkedAt time.Time) {
		t.Helper()
		_, err := integrationPool.Exec(ctx, `
			INSERT INTO delivery_egress_health
				(id, status, checked_at, last_ok_at, last_blocked_at, detail, checks, consecutive_failures, unconfirmed_failure, updated_at,
				 ipv4_status, ipv4_checked_at, ipv4_detail, ipv4_checks,
				 ipv6_status, ipv6_checked_at, ipv6_detail, ipv6_checks)
			VALUES (1::smallint, $1::text, $2::timestamptz,
			        CASE WHEN $1::text = 'ok' THEN $2::timestamptz ELSE NULL END,
			        CASE WHEN $1::text = 'blocked' THEN $2::timestamptz ELSE NULL END,
			        $3::text, $4::jsonb, $5::integer, false, $2::timestamptz,
			        $1::text, $2::timestamptz, $3::text, $4::jsonb,
			        $1::text, $2::timestamptz, $3::text, $4::jsonb)
			ON CONFLICT (id) DO UPDATE SET
				status = EXCLUDED.status,
				checked_at = EXCLUDED.checked_at,
				last_ok_at = CASE WHEN EXCLUDED.status = 'ok' THEN EXCLUDED.checked_at ELSE delivery_egress_health.last_ok_at END,
				last_blocked_at = CASE WHEN EXCLUDED.status = 'blocked' THEN EXCLUDED.checked_at ELSE delivery_egress_health.last_blocked_at END,
				detail = EXCLUDED.detail,
				checks = EXCLUDED.checks,
				consecutive_failures = EXCLUDED.consecutive_failures,
				unconfirmed_failure = EXCLUDED.unconfirmed_failure,
				ipv4_status = EXCLUDED.ipv4_status,
				ipv4_checked_at = EXCLUDED.ipv4_checked_at,
				ipv4_detail = EXCLUDED.ipv4_detail,
				ipv4_checks = EXCLUDED.ipv4_checks,
				ipv6_status = EXCLUDED.ipv6_status,
				ipv6_checked_at = EXCLUDED.ipv6_checked_at,
				ipv6_detail = EXCLUDED.ipv6_detail,
				ipv6_checks = EXCLUDED.ipv6_checks,
				updated_at = EXCLUDED.updated_at
		`, status, checkedAt.UTC(), "detail-"+status, `[{"host":"mx.example:25","ok":true}]`, 0)
		if err != nil {
			t.Fatalf("upsert egress status %s: %v", status, err)
		}
	}

	getAPI := func() egressHealthResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/delivery/egress-health", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/delivery/egress-health status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp egressHealthResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode egress response: %v", err)
		}
		return resp
	}

	upsert("ok", time.Now().UTC())
	if blocked, reason := w.DeliveryEgressGateBlocked(ctx); blocked {
		t.Fatalf("worker gate blocked=%v reason=%q; want unblocked for ok", blocked, reason)
	}
	resp := getAPI()
	if resp.Status != "ok" {
		t.Fatalf("api egress status=%q; want ok", resp.Status)
	}

	upsert("blocked", time.Now().UTC().Add(time.Second))
	if blocked, _ := w.DeliveryEgressGateBlocked(ctx); !blocked {
		t.Fatalf("worker gate blocked=%v; want blocked", blocked)
	}
	resp = getAPI()
	if resp.Status != "blocked" {
		t.Fatalf("api egress status=%q; want blocked", resp.Status)
	}
	if !resp.GateEnabled || !resp.SendingPaused {
		t.Fatalf("blocked api health gate_enabled=%v sending_paused=%v; want both true", resp.GateEnabled, resp.SendingPaused)
	}

	upsert("ok", time.Now().UTC().Add(2*time.Second))
	if blocked, reason := w.DeliveryEgressGateBlocked(ctx); blocked {
		t.Fatalf("worker gate blocked=%v reason=%q; want unblocked after recovery", blocked, reason)
	}
	resp = getAPI()
	if resp.Status != "ok" {
		t.Fatalf("api egress status=%q; want ok after recovery", resp.Status)
	}

	disabled := worker.New(config.Config{DeliveryEgressGateEnabled: false, DeliveryEgressCheckInterval: 5 * time.Minute}, integrationPool, nil, nil, nil, nil, logger)
	server.cfg.DeliveryEgressGateEnabled = false
	upsert("blocked", time.Now().UTC().Add(3*time.Second))
	if blocked, reason := disabled.DeliveryEgressGateBlocked(ctx); blocked {
		t.Fatalf("disabled gate blocked=%v reason=%q; want unblocked when gate disabled", blocked, reason)
	}
	resp = getAPI()
	if resp.Status != "blocked" {
		t.Fatalf("api egress status=%q; want blocked status visible when gate disabled", resp.Status)
	}
	if resp.GateEnabled || resp.SendingPaused {
		t.Fatalf("disabled api health gate_enabled=%v sending_paused=%v; want both false", resp.GateEnabled, resp.SendingPaused)
	}
}

func TestKumoEgressHealthReportsIndependentProviderTargets(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for delivery egress integration")
	}
	ctx := context.Background()
	server := newIntegrationServer(t)
	server.cfg.CampaignTransport = "kumomta"
	server.cfg.DeliveryEgressGateEnabled = true
	now := time.Now().UTC()
	for target, status := range map[string]string{
		"gmail": "ok", "yahoo": "blocked", "outlook": "ok", "generic": "ok",
	} {
		_, err := integrationPool.Exec(ctx, `
			INSERT INTO delivery_egress_targets
				(target, status, checked_at, detail, checks, consecutive_failures)
			VALUES ($1::text, $2::text, $3::timestamptz, $4::text, '[]'::jsonb, 2)
			ON CONFLICT (target) DO UPDATE SET
				status = EXCLUDED.status,
				checked_at = EXCLUDED.checked_at,
				detail = EXCLUDED.detail,
				checks = EXCLUDED.checks,
				consecutive_failures = EXCLUDED.consecutive_failures
		`, target, status, now, target+" probe result")
		if err != nil {
			t.Fatalf("upsert %s egress target: %v", target, err)
		}
	}
	health, err := server.loadDeliveryEgressHealth(ctx)
	if err != nil {
		t.Fatalf("load KumoMTA egress health: %v", err)
	}
	if health.Status != "degraded" || health.SendingPaused {
		t.Fatalf("aggregate Kumo health = %q paused=%v; want degraded and not globally paused",
			health.Status, health.SendingPaused)
	}
	if health.Targets["yahoo"].Status != "blocked" || health.Targets["gmail"].Status != "ok" {
		t.Fatalf("provider target statuses = %#v; want Yahoo blocked while Gmail stays ok", health.Targets)
	}
	if health.PreferredFamily != "ipv4" || health.Families["ipv4"].Status != "degraded" ||
		health.Families["ipv6"].Status != "unknown" {
		t.Fatalf("Kumo family summary = preferred %q, IPv4 %q, IPv6 %q",
			health.PreferredFamily, health.Families["ipv4"].Status, health.Families["ipv6"].Status)
	}
}

func TestDeliveryEgressHealthStaleReadingIsFailOpen(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for delivery egress integration")
	}
	ctx := context.Background()
	orgID := uuid.NewString()
	if _, err := integrationPool.Exec(ctx, `
		INSERT INTO organizations (id, name, slug)
		VALUES ($1::uuid, 'Egress stale', $2::text)
	`, orgID, "egress-stale-"+orgID); err != nil {
		t.Fatalf("create organization: %v", err)
	}

	logger := observability.NewLogger("test", "worker")
	interval := time.Minute
	w := worker.New(config.Config{DeliveryEgressGateEnabled: true, DeliveryEgressCheckInterval: interval}, integrationPool, nil, nil, nil, nil, logger)
	server := newIntegrationServer(t)
	token := integrationToken(t, orgID, "owner")

	_, err := integrationPool.Exec(ctx, `
		INSERT INTO delivery_egress_health
			(id, status, checked_at, last_blocked_at, detail, checks, consecutive_failures, unconfirmed_failure, updated_at,
			 ipv4_status, ipv4_checked_at, ipv4_detail, ipv6_status, ipv6_checked_at, ipv6_detail)
		VALUES (1::smallint, 'blocked', $1::timestamptz, $1::timestamptz, 'old blocked', '[]'::jsonb, 2, false, $1::timestamptz,
		        'blocked', $1::timestamptz, 'old blocked IPv4', 'blocked', $1::timestamptz, 'old blocked IPv6')
		ON CONFLICT (id) DO UPDATE SET
			status = EXCLUDED.status, checked_at = EXCLUDED.checked_at, last_blocked_at = EXCLUDED.last_blocked_at,
			detail = EXCLUDED.detail, checks = EXCLUDED.checks, consecutive_failures = EXCLUDED.consecutive_failures,
			unconfirmed_failure = EXCLUDED.unconfirmed_failure,
			ipv4_status = EXCLUDED.ipv4_status, ipv4_checked_at = EXCLUDED.ipv4_checked_at, ipv4_detail = EXCLUDED.ipv4_detail,
			ipv6_status = EXCLUDED.ipv6_status, ipv6_checked_at = EXCLUDED.ipv6_checked_at, ipv6_detail = EXCLUDED.ipv6_detail,
			updated_at = EXCLUDED.updated_at
	`, time.Now().UTC().Add(-20*time.Minute))
	if err != nil {
		t.Fatalf("insert stale blocked row: %v", err)
	}

	if blocked, reason := w.DeliveryEgressGateBlocked(ctx); blocked {
		t.Fatalf("stale worker gate blocked=%v reason=%q; want fail-open", blocked, reason)
	}
	w.RefreshDeliveryEgressHealthMetricsForTest(ctx)
	if got := observability.DeliveryEgressBlockedValueForTest(); got != 0 {
		t.Fatalf("stale blocked gauge=%v; want 0", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/delivery/egress-health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/delivery/egress-health status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp egressHealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "unknown" {
		t.Fatalf("stale api status=%q; want unknown", resp.Status)
	}
	if resp.Detail == "" || resp.Detail == "old blocked" {
		t.Fatalf("stale api detail=%q; want probe not reporting detail", resp.Detail)
	}
}

func TestDeliveryEgressProbeTracksAddressFamilies(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for delivery egress probe integration")
	}
	ctx := context.Background()
	logger := observability.NewLogger("test", "egress-probe")
	cfg := config.Config{
		DeliveryEgressCheckInterval: 5 * time.Minute,
		DeliveryEgressCheckTimeout:  50 * time.Millisecond,
		DeliveryEgressCheckHosts:    []string{"mx1.example:25", "mx2.example:25"},
	}

	reset := func() {
		t.Helper()
		_, err := integrationPool.Exec(ctx, `DELETE FROM delivery_egress_health WHERE id = 1::smallint`)
		if err != nil {
			t.Fatalf("reset egress health: %v", err)
		}
	}
	read := func() (status, ipv4Status, ipv6Status string, ipv4Failures, ipv6Failures int) {
		t.Helper()
		err := integrationPool.QueryRow(ctx, `
			SELECT status, ipv4_status, ipv6_status, ipv4_consecutive_failures, ipv6_consecutive_failures
			FROM delivery_egress_health WHERE id = 1::smallint
		`).Scan(&status, &ipv4Status, &ipv6Status, &ipv4Failures, &ipv6Failures)
		if err != nil {
			t.Fatalf("read egress health: %v", err)
		}
		return
	}

	failDial := func(network, address string, timeout time.Duration) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 25}, Err: context.DeadlineExceeded}
	}
	ipv6OkDial := func(network, address string, timeout time.Duration) (net.Conn, error) {
		if network == "tcp4" {
			return nil, context.DeadlineExceeded
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	reset()
	checker := egressprobe.NewChecker(integrationPool, cfg, logger)
	checker.SetDialFn(failDial)
	if !checker.RunCheck(ctx) {
		t.Fatal("both failed families should be reported as unreachable")
	}
	status, ipv4Status, ipv6Status, ipv4Failures, ipv6Failures := read()
	if status != "unknown" || ipv4Status != "unknown" || ipv6Status != "unknown" || ipv4Failures != 1 || ipv6Failures != 1 {
		t.Fatalf("first failed cycle = status %q, IPv4 %q/%d, IPv6 %q/%d; want all unknown after one failure",
			status, ipv4Status, ipv4Failures, ipv6Status, ipv6Failures)
	}

	if !checker.RunCheck(ctx) {
		t.Fatal("both failed families should continue to report unreachable")
	}
	status, ipv4Status, ipv6Status, ipv4Failures, ipv6Failures = read()
	if status != "blocked" || ipv4Status != "blocked" || ipv6Status != "blocked" || ipv4Failures != 2 || ipv6Failures != 2 {
		t.Fatalf("second failed cycle = status %q, IPv4 %q/%d, IPv6 %q/%d; want both blocked",
			status, ipv4Status, ipv4Failures, ipv6Status, ipv6Failures)
	}

	checker.SetDialFn(ipv6OkDial)
	if checker.RunCheck(ctx) {
		t.Fatal("one reachable family should make the combined cycle reachable")
	}
	status, ipv4Status, ipv6Status, ipv4Failures, ipv6Failures = read()
	if status != "degraded" || ipv4Status != "blocked" || ipv6Status != "ok" || ipv4Failures != 3 || ipv6Failures != 0 {
		t.Fatalf("partial recovery = status %q, IPv4 %q/%d, IPv6 %q/%d; want IPv4 blocked and IPv6 ok",
			status, ipv4Status, ipv4Failures, ipv6Status, ipv6Failures)
	}

	checker.SetDialFn(func(network, address string, timeout time.Duration) (net.Conn, error) {
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	})
	if checker.RunCheck(ctx) {
		t.Fatal("two successful families should be reachable")
	}
	status, ipv4Status, ipv6Status, ipv4Failures, ipv6Failures = read()
	if status != "ok" || ipv4Status != "ok" || ipv6Status != "ok" || ipv4Failures != 0 || ipv6Failures != 0 {
		t.Fatalf("recovered = status %q, IPv4 %q/%d, IPv6 %q/%d; want both ok",
			status, ipv4Status, ipv4Failures, ipv6Status, ipv6Failures)
	}
}

func TestKumoEgressProbePersistsIndependentProviderHealth(t *testing.T) {
	if integrationPool == nil {
		t.Skip("TEST_DATABASE_URL is required for delivery egress probe integration")
	}
	ctx := context.Background()
	if _, err := integrationPool.Exec(ctx, `DELETE FROM delivery_egress_targets`); err != nil {
		t.Fatalf("reset KumoMTA target health: %v", err)
	}
	cfg := config.Config{
		CampaignTransport:          "kumomta",
		DeliveryEgressCheckTimeout: 50 * time.Millisecond,
		DeliveryEgressCheckHosts:   []string{"gmail:25", "yahoo:25", "outlook:25", "generic:25"},
	}
	checker := egressprobe.NewChecker(integrationPool, cfg, observability.NewLogger("test", "egress-probe"))
	checker.SetDialFn(func(network, address string, timeout time.Duration) (net.Conn, error) {
		if address != "gmail:25" {
			return nil, context.DeadlineExceeded
		}
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	})
	if checker.RunCheck(ctx) {
		t.Fatal("one blocked-check cycle must not report every provider blocked")
	}
	if checker.RunCheck(ctx) {
		t.Fatal("Yahoo/Outlook/generic failures must not mark healthy Gmail as globally blocked")
	}
	rows, err := integrationPool.Query(ctx, `
		SELECT target, status, consecutive_failures
		FROM delivery_egress_targets
	`)
	if err != nil {
		t.Fatalf("read KumoMTA target statuses: %v", err)
	}
	defer rows.Close()
	states := make(map[string]string, 4)
	failures := make(map[string]int, 4)
	for rows.Next() {
		var target, status string
		var count int
		if err := rows.Scan(&target, &status, &count); err != nil {
			t.Fatalf("scan KumoMTA target status: %v", err)
		}
		states[target], failures[target] = status, count
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate KumoMTA target statuses: %v", err)
	}
	if states["gmail"] != "ok" || failures["gmail"] != 0 {
		t.Fatalf("Gmail health = %q with %d failures; want ok/0", states["gmail"], failures["gmail"])
	}
	for _, target := range []string{"yahoo", "outlook", "generic"} {
		if states[target] != "blocked" || failures[target] != 2 {
			t.Errorf("%s health = %q with %d failures; want blocked/2", target, states[target], failures[target])
		}
	}
}
