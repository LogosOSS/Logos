package inference

import (
	"encoding/json"
	"math"
	"testing"

	"logos.local/orchestrator/worker"
)

func TestDecisionDetailsOnlyIncludePermittedPeersAndFiniteEstimates(t *testing.T) {
	var r routingObservation
	choices := []deployment{{model: 1, provider: 2, kind: "logosnode"}, {model: 1, provider: 3, kind: "logosnode"}, {model: 1, provider: 4, kind: "logosnode"}}
	estimates := map[int64]worker.Readiness{2: {Tier: "warm", Seconds: 1.75}, 3: {Tier: "cold", Seconds: math.Inf(1)}, 5: {Tier: "warm"}}
	r.capture(choices, estimates, 7)
	got := r.candidates
	if len(got) != 3 || got[0].Provider != 2 || got[0].Wait == nil || *got[0].Wait != 1.75 || got[0].Depth != 7 ||
		got[1].Provider != 3 || got[1].State != "cold" || got[1].Wait != nil ||
		got[2].Provider != 4 || got[2].State != "unavailable" || got[2].Wait != nil {
		t.Fatalf("unexpected routing snapshot: %+v", got)
	}
	if _, err := json.Marshal(got); err != nil {
		t.Fatal(err)
	}
}
