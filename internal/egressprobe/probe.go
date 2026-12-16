package egressprobe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khayode/email-platform/internal/config"
)

type HostCheck struct {
	Family    string `json:"family"`
	Host      string `json:"host"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
}

type ProbeTarget struct {
	Name string
	Host string
}

type familyState struct {
	Status              string
	ProbeFamily         string
	CheckedAt           *time.Time
	LastOKAt            *time.Time
	LastBlockedAt       *time.Time
	Detail              string
	Checks              []HostCheck
	ConsecutiveFailures int
}

type Checker struct {
	pool   *pgxpool.Pool
	cfg    config.Config
	logger *slog.Logger
	dial   func(network, address string, timeout time.Duration) (net.Conn, error)
}

func NewChecker(pool *pgxpool.Pool, cfg config.Config, logger *slog.Logger) *Checker {
	return &Checker{pool: pool, cfg: cfg, logger: logger}
}

func (c *Checker) SetDialFn(fn func(network, address string, timeout time.Duration) (net.Conn, error)) {
	if fn != nil {
		c.dial = fn
	}
}

// RunCheck probes every KumoMTA target, or one Stalwart address-family target.
func (c *Checker) RunCheck(ctx context.Context) bool {
	now := time.Now().UTC()
	timeout := c.cfg.DeliveryEgressCheckTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if c.cfg.CampaignTransport == "kumomta" {
		return c.runKumoTargetChecks(ctx, now, timeout)
	}

	hosts := c.cfg.DeliveryEgressCheckHosts
	if len(hosts) == 0 {
		hosts = []string{
			"gmail-smtp-in.l.google.com:25",
			"outlook-com.olc.protection.outlook.com:25",
			"mta5.am0.yahoodns.net:25",
		}
	}
	lastCheckedAt, ipv4, ipv6, err := c.loadPreviousStates(ctx)
	if err != nil {
		c.logger.Warn("read previous delivery egress family health", "error", err)
		return false
	}

	interval := c.cfg.DeliveryEgressCheckInterval
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	if !probeIntervalElapsed(lastCheckedAt, now, interval) {
		c.logger.Info("skipping outbound SMTP probe because the persisted connection interval has not elapsed")
		return false
	}

	family := "ipv4"
	host := ""
	label := "IPv4"
	family = probeFamilyForCycle(c.cfg.CampaignTransport, now, interval)
	host = probeHostForCycle(hosts, now, interval)
	network := "tcp4"
	if family == "ipv6" {
		network = "tcp6"
		label = "IPv6"
	}
	checks, reachable := c.probeOneFamily(family, network, []string{host}, timeout)
	if family == "ipv4" {
		ipv4 = nextFamilyState(ipv4, checks, reachable, now, label)
	} else {
		ipv6 = nextFamilyState(ipv6, checks, reachable, now, label)
	}
	status := overallStatus(ipv4.Status, ipv6.Status)
	detail := fmt.Sprintf("IPv4 %s; IPv6 %s", ipv4.Status, ipv6.Status)
	checksJSON, err := json.Marshal(checks)
	if err != nil {
		c.logger.Warn("marshal delivery egress checks", "error", err)
		checksJSON = []byte("[]")
	}
	ipv4ChecksJSON, err := json.Marshal(ipv4.Checks)
	if err != nil {
		c.logger.Warn("marshal IPv4 egress checks", "error", err)
		ipv4ChecksJSON = []byte("[]")
	}
	ipv6ChecksJSON, err := json.Marshal(ipv6.Checks)
	if err != nil {
		c.logger.Warn("marshal IPv6 egress checks", "error", err)
		ipv6ChecksJSON = []byte("[]")
	}
	failures := ipv4.ConsecutiveFailures
	if status == "blocked" {
		failures = min(ipv4.ConsecutiveFailures, ipv6.ConsecutiveFailures)
	}

	_, err = c.pool.Exec(ctx, `
		INSERT INTO delivery_egress_health (
			id, status, checked_at, last_ok_at, last_blocked_at, detail, checks,
			updated_at, consecutive_failures, unconfirmed_failure,
			ipv4_status, ipv4_checked_at, ipv4_last_ok_at, ipv4_last_blocked_at,
			ipv4_detail, ipv4_checks, ipv4_consecutive_failures,
			ipv6_status, ipv6_checked_at, ipv6_last_ok_at, ipv6_last_blocked_at,
			ipv6_detail, ipv6_checks, ipv6_consecutive_failures
		)
		VALUES (
			1::smallint, $1::text, $2::timestamptz,
			CASE WHEN $1::text IN ('ok', 'degraded') THEN $2::timestamptz ELSE NULL::timestamptz END,
			CASE WHEN $1::text = 'blocked' THEN $2::timestamptz ELSE NULL::timestamptz END,
			$3::text, $4::jsonb, $2::timestamptz, $5::integer, false::boolean,
			$6::text, $7::timestamptz, $8::timestamptz, $9::timestamptz,
			$10::text, $11::jsonb, $12::integer,
			$13::text, $14::timestamptz, $15::timestamptz, $16::timestamptz,
			$17::text, $18::jsonb, $19::integer
		)
		ON CONFLICT (id) DO UPDATE SET
			status = EXCLUDED.status,
			checked_at = EXCLUDED.checked_at,
			last_ok_at = CASE WHEN EXCLUDED.status IN ('ok', 'degraded') THEN EXCLUDED.checked_at ELSE delivery_egress_health.last_ok_at END,
			last_blocked_at = CASE WHEN EXCLUDED.status = 'blocked' THEN EXCLUDED.checked_at ELSE delivery_egress_health.last_blocked_at END,
			detail = EXCLUDED.detail,
			checks = EXCLUDED.checks,
			updated_at = EXCLUDED.updated_at,
			consecutive_failures = EXCLUDED.consecutive_failures,
			unconfirmed_failure = false,
			ipv4_status = EXCLUDED.ipv4_status,
			ipv4_checked_at = EXCLUDED.ipv4_checked_at,
			ipv4_last_ok_at = COALESCE(EXCLUDED.ipv4_last_ok_at, delivery_egress_health.ipv4_last_ok_at),
			ipv4_last_blocked_at = COALESCE(EXCLUDED.ipv4_last_blocked_at, delivery_egress_health.ipv4_last_blocked_at),
			ipv4_detail = EXCLUDED.ipv4_detail,
			ipv4_checks = EXCLUDED.ipv4_checks,
			ipv4_consecutive_failures = EXCLUDED.ipv4_consecutive_failures,
			ipv6_status = EXCLUDED.ipv6_status,
			ipv6_checked_at = EXCLUDED.ipv6_checked_at,
			ipv6_last_ok_at = COALESCE(EXCLUDED.ipv6_last_ok_at, delivery_egress_health.ipv6_last_ok_at),
			ipv6_last_blocked_at = COALESCE(EXCLUDED.ipv6_last_blocked_at, delivery_egress_health.ipv6_last_blocked_at),
			ipv6_detail = EXCLUDED.ipv6_detail,
			ipv6_checks = EXCLUDED.ipv6_checks,
			ipv6_consecutive_failures = EXCLUDED.ipv6_consecutive_failures
	`,
		status, now, detail, string(checksJSON), failures,
		ipv4.Status, nullableTime(ipv4.CheckedAt), nullableTime(ipv4.LastOKAt), nullableTime(ipv4.LastBlockedAt),
		ipv4.Detail, string(ipv4ChecksJSON), ipv4.ConsecutiveFailures,
		ipv6.Status, nullableTime(ipv6.CheckedAt), nullableTime(ipv6.LastOKAt), nullableTime(ipv6.LastBlockedAt),
		ipv6.Detail, string(ipv6ChecksJSON), ipv6.ConsecutiveFailures,
	)
	if err != nil {
		c.logger.Warn("persist delivery egress family health", "error", err)
		return status == "blocked"
	}

	c.logger.Info("delivery egress probe check",
		"status", status,
		"ipv4_status", ipv4.Status,
		"ipv6_status", ipv6.Status,
		"probed_family", family,
		"probe_host", host,
		"probe_failed", !reachable,
		"ipv4_consecutive_failures", ipv4.ConsecutiveFailures,
		"ipv6_consecutive_failures", ipv6.ConsecutiveFailures,
		"detail", detail,
	)
	return status == "blocked"
}

func (c *Checker) runKumoTargetChecks(ctx context.Context, now time.Time, timeout time.Duration) bool {
	targets := kumoProbeTargets(c.cfg.DeliveryEgressCheckHosts)
	family := kumoProbeFamily(c.cfg)
	network := "tcp4"
	if family == "ipv6" {
		network = "tcp6"
	}
	blockedCount := 0
	states := make(map[string]familyState, len(targets))
	for _, target := range targets {
		previous, err := c.loadTargetState(ctx, target.Name)
		if err != nil {
			c.logger.Warn("read previous KumoMTA egress target health",
				"target", target.Name, "error", err)
			previous = familyState{Status: "unknown"}
		}
		if previous.ProbeFamily != family {
			previous = familyState{Status: "unknown", ProbeFamily: family}
		}
		checks, reachable := c.probeFamily(family, network, []string{target.Host}, timeout)
		next := nextFamilyState(previous, checks, reachable, now, target.Name)
		next.ProbeFamily = family
		checksJSON, err := json.Marshal(checks)
		if err != nil {
			c.logger.Warn("marshal KumoMTA egress target checks",
				"target", target.Name, "error", err)
			continue
		}
		if err := c.storeTargetState(ctx, target.Name, next, string(checksJSON)); err != nil {
			c.logger.Warn("persist KumoMTA egress target health",
				"target", target.Name, "error", err)
			continue
		}
		states[target.Name] = next
		if next.Status == "blocked" {
			blockedCount++
		}
		c.logger.Info("KumoMTA delivery egress target checked",
			"target", target.Name,
			"probe_family", family,
			"status", next.Status,
			"probe_host", target.Host,
			"probe_failed", !reachable,
			"consecutive_failures", next.ConsecutiveFailures,
			"detail", next.Detail,
		)
	}
	if err := c.storeKumoAggregateState(ctx, now, states); err != nil {
		c.logger.Warn("persist KumoMTA aggregate egress health", "error", err)
	}
	return blockedCount == len(targets)
}

func (c *Checker) storeKumoAggregateState(ctx context.Context, now time.Time, states map[string]familyState) error {
	status := "unknown"
	allBlocked, allOK := len(states) == 4, len(states) == 4
	failures := 0
	for _, target := range []string{"gmail", "yahoo", "outlook", "generic"} {
		state, ok := states[target]
		if !ok {
			allBlocked, allOK = false, false
			continue
		}
		allBlocked = allBlocked && state.Status == "blocked"
		allOK = allOK && state.Status == "ok"
		failures += state.ConsecutiveFailures
	}
	if allBlocked {
		status = "blocked"
	} else if allOK {
		status = "ok"
	}
	detail, err := json.Marshal(states)
	if err != nil {
		return fmt.Errorf("encode KumoMTA target summary: %w", err)
	}
	_, err = c.pool.Exec(ctx, `
		INSERT INTO delivery_egress_health (
			id, status, checked_at, last_ok_at, last_blocked_at, detail, checks,
			updated_at, consecutive_failures, unconfirmed_failure,
			ipv4_status, ipv4_checked_at, ipv4_last_ok_at, ipv4_last_blocked_at,
			ipv4_detail, ipv4_checks, ipv4_consecutive_failures
		)
		VALUES (
			1::smallint, $1::text, $2::timestamptz,
			CASE WHEN $1::text = 'ok' THEN $2::timestamptz ELSE NULL END,
			CASE WHEN $1::text = 'blocked' THEN $2::timestamptz ELSE NULL END,
			$3::text, $4::jsonb, $2::timestamptz, $5::integer, false,
			$1::text, $2::timestamptz,
			CASE WHEN $1::text = 'ok' THEN $2::timestamptz ELSE NULL END,
			CASE WHEN $1::text = 'blocked' THEN $2::timestamptz ELSE NULL END,
			$3::text, $4::jsonb, $5::integer
		)
		ON CONFLICT (id) DO UPDATE SET
			status = EXCLUDED.status,
			checked_at = EXCLUDED.checked_at,
			last_ok_at = COALESCE(EXCLUDED.last_ok_at, delivery_egress_health.last_ok_at),
			last_blocked_at = COALESCE(EXCLUDED.last_blocked_at, delivery_egress_health.last_blocked_at),
			detail = EXCLUDED.detail,
			checks = EXCLUDED.checks,
			updated_at = EXCLUDED.updated_at,
			consecutive_failures = EXCLUDED.consecutive_failures,
			unconfirmed_failure = false,
			ipv4_status = EXCLUDED.ipv4_status,
			ipv4_checked_at = EXCLUDED.ipv4_checked_at,
			ipv4_last_ok_at = COALESCE(EXCLUDED.ipv4_last_ok_at, delivery_egress_health.ipv4_last_ok_at),
			ipv4_last_blocked_at = COALESCE(EXCLUDED.ipv4_last_blocked_at, delivery_egress_health.ipv4_last_blocked_at),
			ipv4_detail = EXCLUDED.ipv4_detail,
			ipv4_checks = EXCLUDED.ipv4_checks,
			ipv4_consecutive_failures = EXCLUDED.ipv4_consecutive_failures
	`, status, now, string(detail), string(detail), failures)
	return err
}

func kumoProbeTargets(hosts []string) []ProbeTarget {
	defaults := []ProbeTarget{
		{Name: "gmail", Host: "gmail-smtp-in.l.google.com:25"},
		{Name: "yahoo", Host: "mta5.am0.yahoodns.net:25"},
		{Name: "outlook", Host: "outlook-com.olc.protection.outlook.com:25"},
		{Name: "generic", Host: "mail.protonmail.ch:25"},
	}
	indexes := make(map[string]int, len(defaults))
	for i, target := range defaults {
		indexes[target.Name] = i
	}
	fallbackOrder := []string{"gmail", "yahoo", "outlook", "generic"}
	if len(hosts) == 3 {
		fallbackOrder = []string{"gmail", "outlook", "yahoo"}
	}
	assigned := make(map[string]bool, len(defaults))
	for i, host := range hosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		target := probeTargetForHost(host)
		if target == "" && i < len(fallbackOrder) && !assigned[fallbackOrder[i]] {
			target = fallbackOrder[i]
		}
		if index, ok := indexes[target]; ok {
			defaults[index].Host = host
			assigned[target] = true
		}
	}
	return defaults
}

func probeTargetForHost(host string) string {
	host = strings.ToLower(host)
	switch {
	case strings.Contains(host, "gmail") || strings.Contains(host, "googlemail") || strings.Contains(host, "google.com"):
		return "gmail"
	case strings.Contains(host, "yahoo") || strings.Contains(host, "ymail") || strings.Contains(host, "rocketmail"):
		return "yahoo"
	case strings.Contains(host, "outlook") || strings.Contains(host, "hotmail") ||
		strings.Contains(host, "live.com") || strings.Contains(host, "protection.outlook"):
		return "outlook"
	case strings.Contains(host, "protonmail"):
		return "generic"
	default:
		return ""
	}
}

func (c *Checker) loadTargetState(ctx context.Context, target string) (familyState, error) {
	var state familyState
	var checks []byte
	err := c.pool.QueryRow(ctx, `
		SELECT status, checked_at, last_ok_at, last_blocked_at, detail,
		       checks, consecutive_failures, probe_family
		FROM delivery_egress_targets
		WHERE target = $1::text
	`, target).Scan(
		&state.Status, &state.CheckedAt, &state.LastOKAt, &state.LastBlockedAt,
		&state.Detail, &checks, &state.ConsecutiveFailures, &state.ProbeFamily,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return familyState{Status: "unknown"}, nil
	}
	if err != nil {
		return familyState{}, err
	}
	if err := json.Unmarshal(checks, &state.Checks); err != nil {
		return familyState{}, fmt.Errorf("decode prior target checks: %w", err)
	}
	return state, nil
}

func (c *Checker) storeTargetState(ctx context.Context, target string, state familyState, checks string) error {
	_, err := c.pool.Exec(ctx, `
		INSERT INTO delivery_egress_targets (
			target, status, checked_at, last_ok_at, last_blocked_at, detail,
			checks, consecutive_failures, updated_at, probe_family
		)
		VALUES ($1::text, $2::text, $3::timestamptz, $4::timestamptz,
		        $5::timestamptz, $6::text, $7::jsonb, $8::integer, $3::timestamptz, $9::text)
		ON CONFLICT (target) DO UPDATE SET
			status = EXCLUDED.status,
			checked_at = EXCLUDED.checked_at,
			last_ok_at = COALESCE(EXCLUDED.last_ok_at, delivery_egress_targets.last_ok_at),
			last_blocked_at = COALESCE(EXCLUDED.last_blocked_at, delivery_egress_targets.last_blocked_at),
			detail = EXCLUDED.detail,
			checks = EXCLUDED.checks,
			consecutive_failures = EXCLUDED.consecutive_failures,
			updated_at = EXCLUDED.updated_at,
			probe_family = EXCLUDED.probe_family
	`, target, state.Status, state.CheckedAt, nullableTime(state.LastOKAt),
		nullableTime(state.LastBlockedAt), state.Detail, checks, state.ConsecutiveFailures, state.ProbeFamily)
	return err
}

func kumoProbeFamily(cfg config.Config) string {
	if cfg.KumoPreferIPv6 && strings.TrimSpace(cfg.KumoEgressIPv6Source) != "" {
		return "ipv6"
	}
	return "ipv4"
}

func probeIntervalElapsed(lastCheckedAt *time.Time, now time.Time, interval time.Duration) bool {
	return lastCheckedAt == nil || now.Sub(*lastCheckedAt) >= interval
}

func probeFamilyForCycle(transport string, now time.Time, interval time.Duration) string {
	if transport == "kumomta" || interval <= 0 {
		return "ipv4"
	}
	seconds := int64(interval.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	slot := now.Unix() / seconds
	if slot%2 == 0 {
		return "ipv4"
	}
	return "ipv6"
}

func probeHostForCycle(hosts []string, now time.Time, interval time.Duration) string {
	if len(hosts) == 0 {
		return ""
	}
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	seconds := int64(interval.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	slot := now.Unix() / seconds
	return strings.TrimSpace(hosts[int(slot%int64(len(hosts)))])
}

func (c *Checker) probeOneFamily(family, network string, hosts []string, timeout time.Duration) ([]HostCheck, bool) {
	if len(hosts) > 1 {
		hosts = hosts[:1]
	}
	return c.probeFamily(family, network, hosts, timeout)
}

func (c *Checker) probeFamily(family, network string, hosts []string, timeout time.Duration) ([]HostCheck, bool) {
	checks := make([]HostCheck, 0, len(hosts))
	anyOK := false
	sourceAddress := ""
	if c.cfg.CampaignTransport == "kumomta" {
		sourceAddress = c.cfg.KumoEgressIPv4Source
		if family == "ipv6" {
			sourceAddress = c.cfg.KumoEgressIPv6Source
		}
	}
	localIP := net.ParseIP(sourceAddress)
	sourceErr := ""
	if sourceAddress != "" && localIP == nil {
		sourceErr = "configured source address is not a valid IP literal"
	} else if localIP != nil && ((network == "tcp4" && localIP.To4() == nil) ||
		(network == "tcp6" && localIP.To4() != nil)) {
		sourceErr = "configured source address does not match probe family"
	}
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		start := time.Now()
		var conn net.Conn
		var err error
		if sourceErr != "" {
			err = fmt.Errorf("%s", sourceErr)
		} else if c.dial != nil {
			conn, err = c.dial(network, host, timeout)
		} else {
			dialer := net.Dialer{Timeout: timeout}
			if localIP != nil {
				dialer.LocalAddr = &net.TCPAddr{IP: localIP}
			}
			conn, err = dialer.Dial(network, host)
		}
		check := HostCheck{Family: family, Host: host, LatencyMS: time.Since(start).Milliseconds()}
		if err != nil {
			check.Detail = truncateErr(err)
		} else {
			_ = conn.Close()
			check.OK = true
			anyOK = true
		}
		checks = append(checks, check)
	}
	if len(checks) == 0 {
		checks = append(checks, HostCheck{
			Family: family,
			Host:   "no-hosts-configured",
			Detail: "no egress check hosts configured",
		})
	}
	return checks, anyOK
}

func (c *Checker) loadPreviousStates(ctx context.Context) (*time.Time, familyState, familyState, error) {
	var lastCheckedAt *time.Time
	var ipv4, ipv6 familyState
	var ipv4Checks, ipv6Checks []byte
	err := c.pool.QueryRow(ctx, `
		SELECT
			checked_at,
			ipv4_status, ipv4_checked_at, ipv4_last_ok_at, ipv4_last_blocked_at,
			ipv4_detail, ipv4_checks, ipv4_consecutive_failures,
			ipv6_status, ipv6_checked_at, ipv6_last_ok_at, ipv6_last_blocked_at,
			ipv6_detail, ipv6_checks, ipv6_consecutive_failures
		FROM delivery_egress_health
		WHERE id = 1::smallint
	`).Scan(
		&lastCheckedAt,
		&ipv4.Status, &ipv4.CheckedAt, &ipv4.LastOKAt, &ipv4.LastBlockedAt,
		&ipv4.Detail, &ipv4Checks, &ipv4.ConsecutiveFailures,
		&ipv6.Status, &ipv6.CheckedAt, &ipv6.LastOKAt, &ipv6.LastBlockedAt,
		&ipv6.Detail, &ipv6Checks, &ipv6.ConsecutiveFailures,
	)
	if err == pgx.ErrNoRows {
		return nil, familyState{Status: "unknown", Checks: []HostCheck{}},
			familyState{Status: "unknown", Checks: []HostCheck{}}, nil
	}
	if err != nil {
		return nil, familyState{}, familyState{}, err
	}
	if ipv4.Checks == nil {
		ipv4.Checks = []HostCheck{}
	}
	if ipv6.Checks == nil {
		ipv6.Checks = []HostCheck{}
	}
	if len(ipv4Checks) > 0 {
		if err := json.Unmarshal(ipv4Checks, &ipv4.Checks); err != nil {
			return nil, familyState{}, familyState{}, fmt.Errorf("decode IPv4 egress checks: %w", err)
		}
	}
	if len(ipv6Checks) > 0 {
		if err := json.Unmarshal(ipv6Checks, &ipv6.Checks); err != nil {
			return nil, familyState{}, familyState{}, fmt.Errorf("decode IPv6 egress checks: %w", err)
		}
	}
	return lastCheckedAt, ipv4, ipv6, nil
}

func nextFamilyState(previous familyState, checks []HostCheck, reachable bool, now time.Time, label string) familyState {
	next := familyState{
		CheckedAt:     &now,
		Checks:        checks,
		LastOKAt:      previous.LastOKAt,
		LastBlockedAt: previous.LastBlockedAt,
	}
	if reachable {
		next.Status = "ok"
		next.ConsecutiveFailures = 0
		next.LastOKAt = &now
		next.Detail = label + " outbound TCP 25 reachable on the selected MX probe target."
		return next
	}

	next.ConsecutiveFailures = previous.ConsecutiveFailures + 1
	if next.ConsecutiveFailures >= 2 {
		next.Status = "blocked"
		next.LastBlockedAt = &now
		next.Detail = label + " outbound TCP 25 failed on the selected MX probe target on two consecutive checks."
	} else {
		next.Status = "unknown"
		next.Detail = label + " outbound TCP 25 failed on the selected MX probe target; awaiting confirmation."
	}
	return next
}

func overallStatus(ipv4Status, ipv6Status string) string {
	if ipv4Status == "blocked" && ipv6Status == "blocked" {
		return "blocked"
	}
	if ipv4Status == "ok" && ipv6Status == "ok" {
		return "ok"
	}
	if ipv4Status == "ok" || ipv6Status == "ok" {
		return "degraded"
	}
	return "unknown"
}

func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return *value
}

func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 240 {
		return msg[:240]
	}
	return msg
}
