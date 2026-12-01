package egressprobe

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/khayode/email-platform/internal/config"
)

func TestProbeFamilyUsesRequestedAddressFamily(t *testing.T) {
	var networks []string
	checker := NewChecker(nil, config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	checker.SetDialFn(func(network, address string, timeout time.Duration) (net.Conn, error) {
		networks = append(networks, network)
		return nil, errors.New("unreachable")
	})

	_, _ = checker.probeFamily("ipv4", "tcp4", []string{"mx.example:25"}, time.Second)
	_, _ = checker.probeFamily("ipv6", "tcp6", []string{"mx.example:25"}, time.Second)
	if len(networks) != 2 || networks[0] != "tcp4" || networks[1] != "tcp6" {
		t.Fatalf("dial networks = %v; want [tcp4 tcp6]", networks)
	}
}

func TestProbeFamilyRejectsInvalidConfiguredSource(t *testing.T) {
	called := false
	checker := NewChecker(nil, config.Config{
		CampaignTransport:    "kumomta",
		KumoEgressIPv6Source: "not-an-ip",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	checker.SetDialFn(func(network, address string, timeout time.Duration) (net.Conn, error) {
		called = true
		return nil, errors.New("unexpected dial")
	})
	checks, reachable := checker.probeFamily("ipv6", "tcp6", []string{"mx.example:25"}, time.Second)
	if called || reachable || len(checks) != 1 || checks[0].Detail == "" {
		t.Fatalf("invalid source probe = checks %v, reachable %v, dial called %v", checks, reachable, called)
	}
}

func TestFamilyHysteresisAndOverallStatus(t *testing.T) {
	now := time.Now().UTC()
	firstFailure := nextFamilyState(familyState{Status: "unknown"}, nil, false, now, "IPv6")
	if firstFailure.Status != "unknown" || firstFailure.ConsecutiveFailures != 1 {
		t.Fatalf("first failed check = %#v; want unknown after one failure", firstFailure)
	}
	secondFailure := nextFamilyState(firstFailure, nil, false, now.Add(time.Minute), "IPv6")
	if secondFailure.Status != "blocked" || secondFailure.ConsecutiveFailures != 2 {
		t.Fatalf("second failed check = %#v; want blocked after two failures", secondFailure)
	}
	recovered := nextFamilyState(secondFailure, nil, true, now.Add(2*time.Minute), "IPv6")
	if recovered.Status != "ok" || recovered.ConsecutiveFailures != 0 {
		t.Fatalf("recovered check = %#v; want ok with cleared failures", recovered)
	}
	if got := overallStatus("blocked", "ok"); got != "degraded" {
		t.Fatalf("overall status with one family blocked = %q; want degraded", got)
	}
	if got := overallStatus("blocked", "blocked"); got != "blocked" {
		t.Fatalf("overall status with both families blocked = %q; want blocked", got)
	}
}

func TestProbeFamilyWithNoHostsFailsOpenAsUnreachable(t *testing.T) {
	checker := NewChecker(nil, config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	checks, reachable := checker.probeFamily("ipv6", "tcp6", nil, time.Second)
	if reachable || len(checks) != 1 || checks[0].Host != "no-hosts-configured" {
		t.Fatalf("empty host probe = checks %v, reachable %v", checks, reachable)
	}
}
