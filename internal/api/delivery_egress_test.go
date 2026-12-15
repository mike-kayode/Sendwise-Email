package api

import "testing"

func TestAggregateTargetEgressStatusDoesNotTreatPartialProviderBlockAsGlobal(t *testing.T) {
	tests := []struct {
		name    string
		targets map[string]egressTargetResponse
		want    string
	}{
		{
			name: "all providers healthy",
			targets: map[string]egressTargetResponse{
				"gmail": {Status: "ok"}, "yahoo": {Status: "ok"},
				"outlook": {Status: "ok"}, "generic": {Status: "ok"},
			},
			want: "ok",
		},
		{
			name: "yahoo blocked only",
			targets: map[string]egressTargetResponse{
				"gmail": {Status: "ok"}, "yahoo": {Status: "blocked"},
				"outlook": {Status: "ok"}, "generic": {Status: "ok"},
			},
			want: "degraded",
		},
		{
			name: "all providers blocked",
			targets: map[string]egressTargetResponse{
				"gmail": {Status: "blocked"}, "yahoo": {Status: "blocked"},
				"outlook": {Status: "blocked"}, "generic": {Status: "blocked"},
			},
			want: "blocked",
		},
		{
			name: "target data missing",
			targets: map[string]egressTargetResponse{
				"gmail": {Status: "blocked"}, "yahoo": {Status: "blocked"},
				"outlook": {Status: "blocked"},
			},
			want: "unknown",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := aggregateTargetEgressStatus(test.targets); got != test.want {
				t.Fatalf("aggregateTargetEgressStatus() = %q, want %q", got, test.want)
			}
		})
	}
}
