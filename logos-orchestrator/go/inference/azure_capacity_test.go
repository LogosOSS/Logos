package inference

import (
	"net/http"
	"testing"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/worker"
)

func azureHeaders(requests, tokens string) http.Header {
	h := make(http.Header)
	if requests != "" {
		h.Set("x-ratelimit-remaining-requests", requests)
	}
	if tokens != "" {
		h.Set("x-ratelimit-remaining-tokens", tokens)
	}
	return h
}

func TestAzureQuotaDoesNotRefreshOmittedDimensions(t *testing.T) {
	var c azureCapacity
	id := azureTarget{1, "route:blue"}
	now := time.Now()
	check := func(id azureTarget, want float64, ready bool) {
		t.Helper()
		if got, ok := c.wait(id, now); got != want || ok != ready {
			t.Fatalf("expected wait %g and available %t, got %g and %t", want, ready, got, ok)
		}
	}
	check(id, 0.3, true)
	c.observe(id, azureHeaders("0", "0"), now)
	check(id, 0, false)
	check(azureTarget{2, id.route}, 0.3, true)
	now = now.Add(30 * time.Second)
	c.observe(id, azureHeaders("5", ""), now)
	check(id, 0, false)
	c.observe(id, azureHeaders("", "invalid"), now)
	now = now.Add(30 * time.Second)
	check(id, 5, true)
	now = now.Add(30 * time.Second)
	check(id, 0.3, true)
	c.observe(id, azureHeaders("0", "500"), now)
	check(id, 0, false)
	c.observe(id, azureHeaders("10", "500"), now)
	check(id, 5, true)
	c.observe(id, azureHeaders("11", ""), now)
	check(id, 0.3, true)
	c.observe(id, azureHeaders("5", "0"), now)
	check(id, 0, false)
	c.observe(id, azureHeaders("50", "5000"), now)
	check(id, 0.3, true)
	now = now.Add(time.Minute)
	c.observe(azureTarget{1, "route:green"}, azureHeaders("5", ""), now)
	if _, ok := c.byTarget[id]; ok {
		t.Fatal("expired deployment retained")
	}
}

func TestAzureLowHeadroomAffectsWaitOnlyWhenEnabled(t *testing.T) {
	for _, mode := range []string{"simple", "demand", "lru"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
			t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
			a := API{Workers: worker.NewRegistry(time.Minute)}
			ds := []deployment{{model: 1, provider: 1, kind: "cloud", privacy: "LOCAL", azureRoute: "route:blue"}, {model: 1, provider: 2, kind: "logosnode", privacy: "LOCAL"}}
			ranked := []classification.Candidate{{ModelID: 1, Weight: 1}}
			pick := func() int64 {
				return a.bestReadyModel(ds, ranked, policy{privacy: "LOCAL"}, func(int64, string) (worker.Readiness, bool) { return worker.Readiness{Seconds: 1, Tier: "warm"}, true }).provider
			}
			if pick() != 1 {
				t.Fatal("unknown headroom should allow the faster deployment")
			}
			id := azureTarget{1, ds[0].azureRoute}
			a.azure.observe(id, azureHeaders("5", "500"), time.Now())
			want := int64(2)
			if mode == "simple" {
				want = 1
			}
			if pick() != want {
				t.Fatal("incorrect low headroom order")
			}
			a.azure.observe(id, azureHeaders("", "0"), time.Now())
			if pick() != 2 {
				t.Fatal("exhausted quota routed to cloud")
			}
			ds[0].azureRoute = ""
			if pick() != 1 {
				t.Fatal("quota affected a non-Azure provider")
			}
		})
	}
}

func TestAzureMissingDeploymentIsUnavailableForAutomaticSelection(t *testing.T) {
	for _, mode := range []string{"simple", "demand", "lru"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
			t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
			a := API{Workers: worker.NewRegistry(time.Minute)}
			// InferenceCandidates falls back to a model identifier if
			// there is no /deployments/<name> in the Azure endpoint.
			cloud := deployment{model: 1, provider: 1, kind: "cloud", privacy: "LOCAL", azureRoute: "model:1"}
			local := deployment{model: 1, provider: 2, kind: "logosnode", privacy: "LOCAL"}
			ranked := []classification.Candidate{{ModelID: 1, Weight: 1}}
			pick := func(options ...deployment) int64 {
				return a.bestReadyModel(options, ranked, policy{privacy: "LOCAL"}, func(int64, string) (worker.Readiness, bool) {
					return worker.Readiness{Seconds: 1, Tier: "warm"}, true
				}).provider
			}
			if pick(cloud) != 0 {
				t.Error("an unregistered deployment was eligible for automatic selection")
			}
			if pick(cloud, local) != local.provider {
				t.Error("an unregistered deployment displaced an available local worker")
			}
			id := azureTarget{provider: cloud.provider, route: cloud.azureRoute}
			a.azure.observe(id, azureHeaders("500", "500"), time.Now())
			if _, stored := a.azure.byTarget[id]; stored || pick(cloud) != 0 {
				t.Error("quota headers cannot create an Azure registration")
			}
			cloud.azureRoute = "route:sample"
			if pick(cloud) != cloud.provider {
				t.Error("missing quota headers excluded a registered deployment")
			}
			cloud.azureRoute = ""
			if pick(cloud) != cloud.provider {
				t.Error("generic cloud route lost eligibility")
			}
		})
	}
}
