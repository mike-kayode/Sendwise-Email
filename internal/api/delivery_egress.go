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
	Status        string                          `json:"status"`
	CheckedAt     *time.Time                      `json:"checked_at,omitempty"`
	LastOKAt      *time.Time                      `json:"last_ok_at,omitempty"`
	LastBlockedAt *time.Time                      `json:"last_blocked_at,omitempty"`
	Detail        string                          `json:"detail,omitempty"`
	Checks        json.RawMessage                 `json:"checks,omitempty"`
	Families      map[string]egressFamilyResponse `json:"families"`
	GateEnabled   bool                            `json:"gate_enabled"`
	SendingPaused bool                            `json:"sending_paused"`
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
		resp.Status = ipv4.Status
	}
	if s.cfg.DeliveryEgressGateEnabled {
		if s.cfg.CampaignTransport == "kumomta" {
			resp.SendingPaused = ipv4.Status == "blocked"
		} else {
			resp.SendingPaused = resp.Status == "blocked"
		}
	}
	if resp.CheckedAt == nil || time.Since(*resp.CheckedAt) > staleAfter {
		resp.Detail = "Egress probe not reporting; last reading is stale. Sends are not paused by this gate."
	} else {
		resp.Detail = "IPv4 " + ipv4.Status + "; IPv6 " + ipv6.Status
	}
	return &resp, nil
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
