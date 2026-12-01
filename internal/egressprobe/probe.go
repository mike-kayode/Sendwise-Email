package egressprobe

import (
	"context"
	"encoding/json"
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

type familyState struct {
	Status              string
	CheckedAt           time.Time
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
	return &Checker{pool: pool, cfg: cfg, logger: logger, dial: net.DialTimeout}
}

func (c *Checker) SetDialFn(fn func(network, address string, timeout time.Duration) (net.Conn, error)) {
	if fn != nil {
		c.dial = fn
	}
}

// RunCheck probes each configured MX over IPv4 and IPv6 and returns true only
// when both families failed during this cycle.
func (c *Checker) RunCheck(ctx context.Context) bool {
	hosts := c.cfg.DeliveryEgressCheckHosts
	if len(hosts) == 0 {
		hosts = []string{
			"gmail-smtp-in.l.google.com:25",
			"outlook-com.olc.protection.outlook.com:25",
			"mta5.am0.yahoodns.net:25",
		}
	}
	timeout := c.cfg.DeliveryEgressCheckTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	now := time.Now().UTC()
	ipv4Checks, ipv4OK := c.probeFamily("ipv4", "tcp4", hosts, timeout)
	ipv6Checks, ipv6OK := c.probeFamily("ipv6", "tcp6", hosts, timeout)
	ipv4, ipv6, err := c.loadPreviousStates(ctx)
	if err != nil {
		c.logger.Warn("read previous delivery egress family health", "error", err)
		return !ipv4OK && !ipv6OK
	}

	ipv4 = nextFamilyState(ipv4, ipv4Checks, ipv4OK, now, "IPv4")
	ipv6 = nextFamilyState(ipv6, ipv6Checks, ipv6OK, now, "IPv6")
	status := overallStatus(ipv4.Status, ipv6.Status)
	detail := fmt.Sprintf("IPv4 %s; IPv6 %s", ipv4.Status, ipv6.Status)
	checks := append(append([]HostCheck(nil), ipv4Checks...), ipv6Checks...)
	checksJSON, err := json.Marshal(checks)
	if err != nil {
		c.logger.Warn("marshal delivery egress checks", "error", err)
		checksJSON = []byte("[]")
	}
	ipv4ChecksJSON, err := json.Marshal(ipv4Checks)
	if err != nil {
		c.logger.Warn("marshal IPv4 egress checks", "error", err)
		ipv4ChecksJSON = []byte("[]")
	}
	ipv6ChecksJSON, err := json.Marshal(ipv6Checks)
	if err != nil {
		c.logger.Warn("marshal IPv6 egress checks", "error", err)
		ipv6ChecksJSON = []byte("[]")
	}
	failures := 0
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
			$6::text, $2::timestamptz, $7::timestamptz, $8::timestamptz,
			$9::text, $10::jsonb, $11::integer,
			$12::text, $2::timestamptz, $13::timestamptz, $14::timestamptz,
			$15::text, $16::jsonb, $17::integer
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
		ipv4.Status, nullableTime(ipv4.LastOKAt), nullableTime(ipv4.LastBlockedAt),
		ipv4.Detail, string(ipv4ChecksJSON), ipv4.ConsecutiveFailures,
		ipv6.Status, nullableTime(ipv6.LastOKAt), nullableTime(ipv6.LastBlockedAt),
		ipv6.Detail, string(ipv6ChecksJSON), ipv6.ConsecutiveFailures,
	)
	if err != nil {
		c.logger.Warn("persist delivery egress family health", "error", err)
		return !ipv4OK && !ipv6OK
	}

	c.logger.Info("delivery egress probe check",
		"status", status,
		"ipv4_status", ipv4.Status,
		"ipv6_status", ipv6.Status,
		"ipv4_failed", !ipv4OK,
		"ipv6_failed", !ipv6OK,
		"ipv4_consecutive_failures", ipv4.ConsecutiveFailures,
		"ipv6_consecutive_failures", ipv6.ConsecutiveFailures,
		"detail", detail,
	)
	return !ipv4OK && !ipv6OK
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

func (c *Checker) loadPreviousStates(ctx context.Context) (familyState, familyState, error) {
	var ipv4, ipv6 familyState
	err := c.pool.QueryRow(ctx, `
		SELECT
			ipv4_status, ipv4_last_ok_at, ipv4_last_blocked_at, ipv4_detail, ipv4_consecutive_failures,
			ipv6_status, ipv6_last_ok_at, ipv6_last_blocked_at, ipv6_detail, ipv6_consecutive_failures
		FROM delivery_egress_health
		WHERE id = 1::smallint
	`).Scan(
		&ipv4.Status, &ipv4.LastOKAt, &ipv4.LastBlockedAt, &ipv4.Detail, &ipv4.ConsecutiveFailures,
		&ipv6.Status, &ipv6.LastOKAt, &ipv6.LastBlockedAt, &ipv6.Detail, &ipv6.ConsecutiveFailures,
	)
	if err == pgx.ErrNoRows {
		return familyState{Status: "unknown"}, familyState{Status: "unknown"}, nil
	}
	return ipv4, ipv6, err
}

func nextFamilyState(previous familyState, checks []HostCheck, reachable bool, now time.Time, label string) familyState {
	next := familyState{
		CheckedAt:     now,
		Checks:        checks,
		LastOKAt:      previous.LastOKAt,
		LastBlockedAt: previous.LastBlockedAt,
	}
	if reachable {
		next.Status = "ok"
		next.ConsecutiveFailures = 0
		next.LastOKAt = &now
		next.Detail = label + " outbound TCP 25 reachable on at least one configured MX."
		return next
	}

	next.ConsecutiveFailures = previous.ConsecutiveFailures + 1
	if next.ConsecutiveFailures >= 2 {
		next.Status = "blocked"
		next.LastBlockedAt = &now
		next.Detail = label + " outbound TCP 25 failed for all configured MX hosts on two consecutive checks."
	} else {
		next.Status = "unknown"
		next.Detail = label + " outbound TCP 25 failed for all configured MX hosts; awaiting confirmation."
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
