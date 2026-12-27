package inference

import (
	"math"
	"net/http"
	"testing"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/worker"
)

func TestModelWeightSpan(t *testing.T) {
	a := API{Workers: worker.NewRegistry(time.Minute)}
	for _, tc := range []struct {
		weights []float64
		want    float64
	}{
		{nil, 1}, {[]float64{5}, 1}, {[]float64{20}, 4}, {[]float64{5, 10}, 5},
		{[]float64{12, 13}, 2.6}, {[]float64{-3, 5}, 8}, {[]float64{-3, -1}, 2},
		{[]float64{7, 7}, 1.4}, {[]float64{0, 0}, 1},
	} {
		var ranked []classification.Candidate
		for i, w := range tc.weights {
			ranked = append(ranked, classification.Candidate{ModelID: int64(i + 1), Weight: w})
		}
		if got := a.ranking(ranked).span; math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%v span=%g, want %g", tc.weights, got, tc.want)
		}
	}
}

func TestModelWaitCorrection(t *testing.T) {
	for _, tc := range []struct{ weight, span, wait, want float64 }{
		{10, 5, 0, 10}, {10, 5, -1, 10}, {10, 0, 30, 10}, {10, 5, 30, 6.25},
		{10, 5, 60, 2.5}, {10, 5, 120, 2.5}, {10, 5, math.Inf(1), 2.5}, {-3, 8, 45, -12},
	} {
		if score := correctedWeight(tc.weight, tc.span, tc.wait, true); score != tc.want {
			t.Errorf("%+v: %g", tc, score)
		}
	}
	if correctedWeight(12, 5, 2.5, true) <= correctedWeight(10, 5, 2.5, true) {
		t.Error("equal wait reversed the ordering")
	}
	if correctedWeight(10, 5, 0, true) <= correctedWeight(13, 5, 45, true) {
		t.Error("ignored cold start penalty")
	}
	if correctedWeight(10, 5, 120, false) != -120 {
		t.Error("single model wait was capped")
	}
}

func TestReadinessUnitsAndUnavailableRoute(t *testing.T) {
	for _, tc := range []struct {
		state        worker.Readiness
		milliseconds string
	}{
		{worker.Readiness{Seconds: 45, Tier: "cold", Warmth: -1}, "45000"},
		{worker.Readiness{Tier: "warm"}, "0"},
		{worker.Readiness{}, ""},
	} {
		h := make(http.Header)
		decisionHeaders(h, tc.state)
		if h.Get("X-Logos-ETTFT-Ms") != tc.milliseconds || h.Get("X-Logos-ETTFT-Tier") != tc.state.Tier {
			t.Fatal(h)
		}
	}
}
