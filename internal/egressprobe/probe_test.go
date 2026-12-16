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

func TestProbeOneFamilyMakesAtMostOneConnectionAttempt(t *testing.T) {
	var calls int
	checker := NewChecker(nil, config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	checker.SetDialFn(func(network, address string, timeout time.Duration) (net.Conn, error) {
		calls++
		return nil, errors.New("unreachable")
	})

	checks, _ := checker.probeOneFamily("ipv4", "tcp4", []string{
		"gmail.example:25",
		"outlook.example:25",
		"yahoo.example:25",
	}, time.Second)
	if calls != 1 || len(checks) != 1 || checks[0].Host != "gmail.example:25" {
		t.Fatalf("probe attempts=%d checks=%v; want one attempt to the first host", calls, checks)
	}
}

func TestKumoProbeTargetsCoverEachProviderAndUseConfiguredHosts(t *testing.T) {
	targets := kumoProbeTargets([]string{"g:25", "y:25", "o:25", "x:25"})
	if len(targets) != 4 {
		t.Fatalf("Kumo targets = %d, want four: %#v", len(targets), targets)
	}
	for i, want := range []ProbeTarget{
		{Name: "gmail", Host: "g:25"},
		{Name: "yahoo", Host: "y:25"},
		{Name: "outlook", Host: "o:25"},
		{Name: "generic", Host: "x:25"},
	} {
		if targets[i] != want {
			t.Errorf("target[%d] = %#v, want %#v", i, targets[i], want)
		}
	}
}

func TestKumoProbeTargetsRetainGenericDefaultForLegacyThreeHostConfig(t *testing.T) {
	targets := kumoProbeTargets([]string{"g:25", "y:25", "o:25"})
	if got := targets[3]; got.Name != "generic" || got.Host != "mail.protonmail.ch:25" {
		t.Fatalf("generic target = %#v, want default generic SMTP host", got)
	}
}

func TestKumoProbeFamilyMatchesConfiguredEgressPath(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Config
		want string
	}{
		{
			name: "IPv6 preferred with source",
			cfg: config.Config{
				KumoPreferIPv6:       true,
				KumoEgressIPv6Source: "2001:db8::1",
			},
			want: "ipv6",
		},
		{
			name: "IPv6 preference without source falls back",
			cfg:  config.Config{KumoPreferIPv6: true},
			want: "ipv4",
		},
		{
			name: "preference disabled",
			cfg: config.Config{
				KumoPreferIPv6:       false,
				KumoEgressIPv6Source: "2001:db8::1",
			},
			want: "ipv4",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := kumoProbeFamily(tt.cfg); got != tt.want {
				t.Fatalf("probe family = %q; want %q", got, tt.want)
			}
		})
	}
}

func TestKumoProbeTargetsRecognizeExistingHostOrder(t *testing.T) {
	targets := kumoProbeTargets([]string{
		"gmail-smtp-in.l.google.com:25",
		"outlook-com.olc.protection.outlook.com:25",
		"mta5.am0.yahoodns.net:25",
	})
	if targets[1].Name != "yahoo" || targets[1].Host != "mta5.am0.yahoodns.net:25" {
		t.Fatalf("legacy Yahoo target = %#v", targets[1])
	}
	if targets[2].Name != "outlook" || targets[2].Host != "outlook-com.olc.protection.outlook.com:25" {
		t.Fatalf("legacy Outlook target = %#v", targets[2])
	}
}

func TestKumoProbeTargetsPreserveLegacyOrderForCustomThreeHostConfig(t *testing.T) {
	targets := kumoProbeTargets([]string{"mx-g:25", "mx-o:25", "mx-y:25"})
	if targets[1].Host != "mx-y:25" || targets[2].Host != "mx-o:25" {
		t.Fatalf("legacy custom target order: Yahoo=%q Outlook=%q", targets[1].Host, targets[2].Host)
	}
}

func TestProbeFamilyForCycleUsesPrimaryAndAlternateFamilies(t *testing.T) {
	interval := 15 * time.Minute
	firstSlot := time.Unix(0, 0)
	nextSlot := firstSlot.Add(interval)
	if got := probeFamilyForCycle("kumomta", nextSlot, interval); got != "ipv4" {
		t.Fatalf("KumoMTA probe family = %q; want primary IPv4", got)
	}
	if got := probeFamilyForCycle("stalwart", firstSlot, interval); got != "ipv4" {
		t.Fatalf("first Stalwart probe family = %q; want IPv4", got)
	}
	if got := probeFamilyForCycle("stalwart", nextSlot, interval); got != "ipv6" {
		t.Fatalf("next Stalwart probe family = %q; want IPv6", got)
	}
}

func TestProbeIntervalSurvivesProcessRestart(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	lastCheck := now.Add(-14 * time.Minute)
	if probeIntervalElapsed(&lastCheck, now, 15*time.Minute) {
		t.Fatal("probe interval elapsed after only 14 minutes")
	}
	lastCheck = now.Add(-15 * time.Minute)
	if !probeIntervalElapsed(&lastCheck, now, 15*time.Minute) {
		t.Fatal("probe interval did not elapse after 15 minutes")
	}
	if !probeIntervalElapsed(nil, now, 15*time.Minute) {
		t.Fatal("probe should be due when no prior check exists")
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
