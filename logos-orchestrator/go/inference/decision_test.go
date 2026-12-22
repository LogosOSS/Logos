package inference

import (
	"net/http"
	"testing"

	"logos.local/orchestrator/worker"
)

func TestLeasePredictionHeadersAndRerouteAccounting(t *testing.T) {
	choices := []deployment{{provider: 1, providerName: "original"}, {provider: 2, providerName: "serving"}}
	states := map[int64]worker.Readiness{1: {Seconds: 12, Tier: "cold_reclaim", Warmth: -1}, 2: {Seconds: 30, Tier: "warm", Warmth: 2}}
	for _, tc := range []struct {
		predicted                   int64
		tier, millis, warmth, label string
		cold, rerouted              bool
	}{
		{1, "cold_reclaim", "12000", "-1", "original", true, true},
		{2, "warm", "30000", "2", "serving", false, false},
		{0, "warm", "30000", "2", "serving", false, false},
	} {
		lease := &worker.WarmLease{Provider: 2, PredictedProvider: tc.predicted}
		p := predictionFor(lease, "serving", choices, states)
		if p.rerouted != tc.rerouted || p.provider != tc.label || p.state.ColdStart() != tc.cold || lease.Provider != 2 {
			t.Errorf("wrong dispatch accounting %+v", p)
		}
		h := make(http.Header)
		decisionHeaders(h, p.state)
		if h.Get("X-Logos-ETTFT-Ms") != tc.millis || h.Get("X-Logos-ETTFT-Tier") != tc.tier || h.Get("X-Logos-Warmth-State") != tc.warmth {
			t.Errorf("headers %v", h)
		}
	}
}
