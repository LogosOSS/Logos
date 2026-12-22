package inference

import (
	"math"
	"testing"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/worker"
)

func classifiedLocals(t *testing.T, mode string) (*API, []deployment, []classification.Candidate) {
	t.Helper()
	t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	a := &API{Workers: worker.NewRegistry(time.Minute)}
	all := []deployment{{model: 1, provider: 10, name: "first", kind: "logosnode", privacy: "LOCAL"}, {model: 2, provider: 20, name: "second", kind: "logosnode", privacy: "LOCAL"}}
	ranked := []classification.Candidate{{ModelID: 1, Weight: 10}, {ModelID: 2, Weight: 10}}
	return a, all, ranked
}

func TestAutomaticModelTies(t *testing.T) {
	a, all, ranked := classifiedLocals(t, "demand")
	estimate := func(int64, string) (worker.Readiness, bool) { return worker.Readiness{Tier: "warm"}, true }
	var wins int
	for range 500 {
		if a.bestReadyModel(all, ranked, policy{privacy: "LOCAL"}, estimate).model == 2 {
			wins++
		}
	}
	if wins < 150 || wins > 350 {
		t.Fatalf("second model won %d out of 500 equal draws", wins)
	}
	ranked[1].Weight -= 2e-9
	for range 100 {
		if a.bestReadyModel(all, ranked, policy{privacy: "LOCAL"}, estimate).model != 1 {
			t.Fatal("unequal scores treated as a tie")
		}
	}
}

func TestAutomaticInfiniteWaitTie(t *testing.T) {
	a, all, ranked := classifiedLocals(t, "lru")
	all[1].model = 1
	got := a.bestReadyModel(all, ranked[:1], policy{privacy: "LOCAL"}, func(int64, string) (worker.Readiness, bool) {
		return worker.Readiness{Tier: "warm", Seconds: math.Inf(1)}, true
	})
	if got.model != 1 {
		t.Fatal("infinite wait dropped all available candidates")
	}
}

func TestAutomaticModelPrefixBonus(t *testing.T) {
	for _, tc := range []struct {
		mode, tier   string
		delay        float64
		cached, want int64
	}{
		{"demand", "warm", 4, 20, 2},
		{"lru", "warm", 6, 20, 1},
		{"demand", "cold", 0, 20, 1},
		{"demand", "sleeping", 0, 20, 1},
		{"demand", "warm", 0, 10, 1},
		{"simple", "warm", 0, 20, 1},
	} {
		a, all, ranked := classifiedLocals(t, tc.mode)
		ranked[1].Weight = 9.5
		p := policy{privacy: "LOCAL", affinity: map[int64]int64{2: tc.cached}}
		got := a.bestReadyModel(all, ranked, p, func(id int64, _ string) (worker.Readiness, bool) {
			if id == 20 {
				return worker.Readiness{Seconds: tc.delay, Tier: tc.tier}, true
			}
			return worker.Readiness{Tier: "warm"}, true
		})
		if got.model != tc.want {
			t.Errorf("%+v got model %d", tc, got.model)
		}
	}
}

func TestAutomaticModelWeightedTies(t *testing.T) {
	a, all, ranked := classifiedLocals(t, "lru")
	ranked[1].Weight -= 5e-10
	var wins int
	for range 4000 {
		got := a.bestReadyModel(all, ranked, policy{privacy: "LOCAL"}, func(id int64, _ string) (worker.Readiness, bool) {
			weight := 100.
			if id == 20 {
				weight = 300
			}
			return worker.Readiness{Tier: "warm", GPUWeight: weight}, true
		})
		if got.model == 2 {
			wins++
		}
	}
	if wins < 2800 || wins > 3200 {
		t.Fatalf("second model won %d out of 4000 weighted draws", wins)
	}
}

func TestAutomaticTieZoneAnchorsAtBest(t *testing.T) {
	for _, tc := range []struct{ best, other float64 }{
		{0, -1e-9}, {0, -1.8e-9}, {math.Inf(1), math.Inf(-1)}, {-61, math.Inf(-1)},
	} {
		options := []scoredChoice{{0, tc.best, 100}, {1, tc.other, 100}}
		for range 100 {
			if got := drawChoice(options, tc.best); got != 0 {
				t.Fatalf("outside tie zone %+v", tc)
			}
		}
	}
}
