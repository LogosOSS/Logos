package inference

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/worker"
)

func TestUnavailableLocalDeploymentFailsBeforeStreaming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := API{Workers: worker.NewRegistry(time.Minute)}
		ds := []deployment{{model: 1, name: "m", provider: 11, kind: "logosnode"}}
		check := func(expected time.Duration) {
			t.Helper()
			start := time.Now()
			problem := a.awaitConnection(t.Context(), ds, map[string]any{"timeout_s": json.Number("0.125")}, false)
			if problem == nil || problem.code != 404 || time.Since(start) != expected {
				t.Fatalf("error %v after %v", problem, time.Since(start))
			}
		}
		check(125 * time.Millisecond)
		time.Sleep(2 * time.Minute)
		check(0)
	})
}

func TestAutomaticReconnectAppliesOnlyToEligibleLocalExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := API{Workers: worker.NewRegistry(time.Minute)}
		local := deployment{model: 1, name: "m", kind: "logosnode", provider: 11, privacy: "LOCAL"}
		cloud := deployment{model: 1, name: "m", kind: "cloud", provider: 12, privacy: "CLOUD_IN_EU_BY_EU_PROVIDER"}
		ranked := []classification.Candidate{{ModelID: 1, Weight: 1}}
		p := policy{privacy: "CLOUD_IN_EU_BY_EU_PROVIDER"}
		start := time.Now()
		if selected, problem := a.automaticDeployment(t.Context(), []deployment{local, cloud}, ranked, p, nil, true); problem != nil || selected.provider != cloud.provider {
			t.Fatal("available cloud deployment blocked", selected, problem)
		}
		if _, problem := a.automaticDeployment(t.Context(), []deployment{local}, ranked, p, nil, false); problem == nil || problem.code != 503 {
			t.Fatal("job preflight", problem)
		}
		denied := local
		denied.privacy = "THIRD_PARTY_HARDWARE"
		unranked := local
		unranked.model = 2
		if _, problem := a.automaticDeployment(t.Context(), []deployment{denied, unranked}, ranked, p, nil, true); problem == nil || problem.code != 404 || time.Since(start) != 0 {
			t.Fatal("waited for an unauthorized or unranked deployment", problem)
		}
		if _, problem := a.automaticDeployment(t.Context(), []deployment{local}, ranked, p, nil, true); problem == nil || problem.code != 404 || time.Since(start) != 2*time.Minute {
			t.Fatal("missing reconnect window for local execution", problem)
		}
	})
}
