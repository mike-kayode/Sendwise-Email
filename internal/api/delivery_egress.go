package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/khayode/email-platform/internal/httpx"
)

type egressHealthResponse struct {
	Status          string                          `json:"status"`
	CheckedAt       *time.Time                      `json:"checked_at,omitempty"`
	LastOKAt        *time.Time                      `json:"last_ok_at,omitempty"`
	LastBlockedAt   *time.Time                      `json:"last_blocked_at,omitempty"`
	Detail          string                          `json:"detail,omitempty"`
	Checks          json.RawMessage                 `json:"checks,omitempty"`
	Families        map[string]egressFamilyResponse `json:"families"`
	Targets         map[string]egressTargetResponse `json:"targets,omitempty"`
	PreferredFamily string                          `json:"preferred_family,omitempty"`
	GateEnabled     bool                            `json:"gate_enabled"`
	SendingPaused   bool                            `json:"sending_paused"`
}

type egressTargetResponse struct {
	ProbeFamily   string          `json:"probe_family"`
	Status        string          `json:"status"`
	CheckedAt     *time.Time      `json:"checked_at,omitempty"`
	LastOKAt      *time.Time      `json:"last_ok_at,omitempty"`
	LastBlockedAt *time.Time      `json:"last_blocked_at,omitempty"`
	Detail        string          `json:"detail,omitempty"`
	Checks        json.RawMessage `json:"checks,omitempty"`
}

type egressFamilyResponse struct {
	Status        string          `json:"status"`
	CheckedAt     *time.Time      `json:"checked_at,omitempty"`
	LastOKAt      *time.Time      `json:"last_ok_at,omitempty"`
	LastBlockedAt *time.Time      `json:"last_blocked_at,omitempty"`
	Detail        string          `json:"detail,omitempty"`
	Checks        json.RawMessage `json:"checks,omitempty"`
}

func (s *Server) getDeliveryEgressHealth(w http.ResponseWriter, r *http.Request) {
	resp, err := s.loadDeliveryEgressHealth(r.Context())
	if err != nil {
		s.logger.Error("load delivery egress health", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Could not load delivery egress health.")
		return
	}
	httpx.JSON(w, http.StatusOK, resp)
}

func (s *Server) loadDeliveryEgressHealth(ctx context.Context) (*egressHealthResponse, error) {
	var resp egressHealthResponse
	resp.GateEnabled = s.cfg.DeliveryEgressGateEnabled
	if s.cfg.CampaignTransport == "kumomta" {
		resp.PreferredFamily = "ipv4"
		if s.cfg.KumoPreferIPv6 && s.cfg.KumoEgressIPv6Source != "" {
			resp.PreferredFamily = "ipv6"
		}
	}
	var checks, ipv4Checks, ipv6Checks []byte
	var ipv4, ipv6 egressFamilyResponse
	err := s.pool.QueryRow(ctx, `
		SELECT status, checked_at, last_ok_at, last_blocked_at, COALESCE(detail, ''),
		       COALESCE(checks, '[]'::jsonb),
		       ipv4_status, ipv4_checked_at, ipv4_last_ok_at, ipv4_last_blocked_at,
		       COALESCE(ipv4_detail, ''), COALESCE(ipv4_checks, '[]'::jsonb),
		       ipv6_status, ipv6_checked_at, ipv6_last_ok_at, ipv6_last_blocked_at,
		       COALESCE(ipv6_detail, ''), COALESCE(ipv6_checks, '[]'::jsonb)
		FROM delivery_egress_health
		WHERE id = 1::smallint
	`).Scan(
		&resp.Status, &resp.CheckedAt, &resp.LastOKAt, &resp.LastBlockedAt, &resp.Detail, &checks,
		&ipv4.Status, &ipv4.CheckedAt, &ipv4.LastOKAt, &ipv4.LastBlockedAt, &ipv4.Detail, &ipv4Checks,
		&ipv6.Status, &ipv6.CheckedAt, &ipv6.LastOKAt, &ipv6.LastBlockedAt, &ipv6.Detail, &ipv6Checks,
	)
	if err != nil {
		if err == pgx.ErrNoRows {
			return &egressHealthResponse{
				Status:      "unknown",
				Detail:      "No egress health check has run yet.",
				Checks:      json.RawMessage("[]"),
				GateEnabled: s.cfg.DeliveryEgressGateEnabled,
				Families: map[string]egressFamilyResponse{
					"ipv4": {Status: "unknown", Detail: "Probe not reporting.", Checks: json.RawMessage("[]")},
					"ipv6": {Status: "unknown", Detail: "Probe not reporting.", Checks: json.RawMessage("[]")},
				},
			}, nil
		}
		return nil, err
	}
	if len(checks) == 0 {
		checks = []byte("[]")
	}
	resp.Checks = json.RawMessage(checks)
	if len(ipv4Checks) == 0 {
		ipv4Checks = []byte("[]")
	}
	if len(ipv6Checks) == 0 {
		ipv6Checks = []byte("[]")
	}
	if string(ipv4Checks) == "null" {
		ipv4Checks = []byte("[]")
	}
	if string(ipv6Checks) == "null" {
		ipv6Checks = []byte("[]")
	}
	ipv4.Checks = json.RawMessage(ipv4Checks)
	ipv6.Checks = json.RawMessage(ipv6Checks)
	interval := s.cfg.DeliveryEgressCheckInterval
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	staleAfter := 3 * interval
	markStale := func(family *egressFamilyResponse) {
		if family.CheckedAt == nil || time.Since(*family.CheckedAt) > staleAfter {
			family.Status = "unknown"
			family.Detail = "Egress probe not reporting; last reading is stale."
		}
	}
	markStale(&ipv4)
	markStale(&ipv6)
	resp.Families = map[string]egressFamilyResponse{"ipv4": ipv4, "ipv6": ipv6}
	resp.Status = aggregateEgressStatus(ipv4.Status, ipv6.Status)
	if s.cfg.CampaignTransport == "kumomta" {
		targets, err := s.loadDeliveryEgressTargets(ctx, staleAfter)
		if err != nil {
			return nil, err
		}
		resp.Targets = targets
		resp.Status = aggregateTargetEgressStatus(targets)
		resp.Detail = "KumoMTA prefers " + resp.PreferredFamily + " egress when the MX supports it; the gate applies independently to each recipient provider."
		unpreferredFamily := "ipv6"
		if resp.PreferredFamily == "ipv6" {
			unpreferredFamily = "ipv4"
		}
		resp.Families = map[string]egressFamilyResponse{
			unpreferredFamily: {
				Status: "unknown",
				Detail: "Not the configured KumoMTA probe family.",
			},
			resp.PreferredFamily: {
				Status: resp.Status,
				Detail: "Aggregate provider health for the configured KumoMTA probe family.",
			},
		}
		resp.SendingPaused = s.cfg.DeliveryEgressGateEnabled && resp.Status == "blocked"
		return &resp, nil
	}
	if s.cfg.DeliveryEgressGateEnabled {
		resp.SendingPaused = resp.Status == "blocked"
	}
	if resp.CheckedAt == nil || time.Since(*resp.CheckedAt) > staleAfter {
		resp.Detail = "Egress probe not reporting; last reading is stale. Sends are not paused by this gate."
	} else {
		resp.Detail = "IPv4 " + ipv4.Status + "; IPv6 " + ipv6.Status
	}
	return &resp, nil
}

func (s *Server) loadDeliveryEgressTargets(ctx context.Context, staleAfter time.Duration) (map[string]egressTargetResponse, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT target, status, checked_at, last_ok_at, last_blocked_at,
		       COALESCE(detail, ''), COALESCE(checks, '[]'::jsonb), probe_family
		FROM delivery_egress_targets
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	targets := make(map[string]egressTargetResponse, 4)
	for rows.Next() {
		var target string
		var item egressTargetResponse
		var checks []byte
		if err := rows.Scan(
			&target, &item.Status, &item.CheckedAt, &item.LastOKAt, &item.LastBlockedAt,
			&item.Detail, &checks, &item.ProbeFamily,
		); err != nil {
			return nil, err
		}
		if len(checks) == 0 || string(checks) == "null" {
			checks = []byte("[]")
		}
		item.Checks = json.RawMessage(checks)
		expectedFamily := "ipv4"
		if s.cfg.KumoPreferIPv6 && s.cfg.KumoEgressIPv6Source != "" {
			expectedFamily = "ipv6"
		}
		if item.CheckedAt == nil || time.Since(*item.CheckedAt) > staleAfter || item.ProbeFamily != expectedFamily {
			item.Status = "unknown"
			item.Detail = "Egress probe has no fresh reading for the configured address family."
		}
		targets[target] = item
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return targets, nil
}

func aggregateTargetEgressStatus(targets map[string]egressTargetResponse) string {
	if len(targets) < 4 {
		return "unknown"
	}
	blocked, ok := 0, 0
	for _, target := range targets {
		switch target.Status {
		case "blocked":
			blocked++
		case "ok":
			ok++
		}
	}
	if blocked == 4 {
		return "blocked"
	}
	if blocked > 0 {
		return "degraded"
	}
	if ok == 4 {
		return "ok"
	}
	return "unknown"
}

func aggregateEgressStatus(ipv4Status, ipv6Status string) string {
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
