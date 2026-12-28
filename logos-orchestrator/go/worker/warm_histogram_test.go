package worker

import (
	"encoding/json"
	"maps"
	"testing"
)

func TestWarmTokenEstimateUsesExistingWorkerHistogram(t *testing.T) {
	f := residentFixture()
	row := f["lanes"].([]any)[0].(map[string]any)
	row["num_parallel"] = 2
	// The fourth of eight observations lies halfway through the second bucket.
	metrics := map[string]any{"ttft_histogram": map[string]int{"0.125": 2, "0.375": 6, "+Inf": 8}}
	row["backend_metrics"] = metrics
	r, s, _ := residentRegistry(t, f)
	r.latency = map[latencyKey]latencyValue{{"resident", 7, "e2e"}: {4, 1}}
	check := func(queue, learned, prefill float64) {
		t.Helper()
		got, ok := r.Estimate(7, "resident", 8)
		if !ok || got.Tier != "warm" || got.Seconds != queue+learned+prefill || got.Learned != learned || got.Queue != queue || got.Prefill != prefill {
			t.Fatalf("got %+v, want queue %g, learned %g, prefill %g", got, queue, learned, prefill)
		}
	}
	check(0, .25, 0)
	metrics["queue_waiting"] = 1
	s.warm.observe(coldRuntime(t, f))
	check(2, 0, 0)
	delete(metrics, "queue_waiting")
	s.warm.observe(coldRuntime(t, f))
	r.latency[latencyKey{"resident", 7, "ttft"}] = latencyValue{.0625, 1}
	check(0, .0625, 0)
	r.latency[latencyKey{"resident", 7, "prefill_per_token"}] = latencyValue{.015625, 1}
	check(0, .0625, .125)
	delete(r.latency, latencyKey{"resident", 7, "ttft"})
	check(0, 0, .125)
}

func TestWarmTokenEstimateTracksRoutableCopies(t *testing.T) {
	f := residentFixture()
	main := f["lanes"].([]any)[0].(map[string]any)
	main["backend_metrics"] = map[string]any{"ttft_histogram": map[string]int{"0.5": 2, "+Inf": 2}}
	other := maps.Clone(main)
	other["lane_id"] = "other"
	other["context_length"] = 1024
	other["backend_metrics"] = map[string]any{"ttft_histogram": map[string]int{"0.125": 2, "+Inf": 2}}
	f["lanes"] = []any{main, other}
	r, s, _ := residentRegistry(t, f)
	check := func(want float64) {
		t.Helper()
		if got, ok := r.Estimate(7, "resident", 8); !ok || got.Seconds != want {
			t.Fatalf("got %+v, want %g", got, want)
		}
	}
	check(.0625)
	if got, ok := r.Estimate(7, "resident", 1025); !ok || got.Seconds != .25 {
		t.Fatalf("shorter lane cannot serve the full prompt: %+v", got)
	}
	s.residency.restarting = map[string]bool{"other": true}
	check(.25)
	// The next status replaces the previous histogram, including on a reset.
	delete(main, "backend_metrics")
	s.warm.observe(coldRuntime(t, f))
	check(0)
}

func TestWarmTokenMedianRejectsUnusableBuckets(t *testing.T) {
	for _, raw := range []string{"", "{}", `{"0.1":1}`, `{"+Inf":2}`, `{"0.1":0,"+Inf":0}`, `{"0.1":1,"+Inf":4}`, `{"0.1":3,"+Inf":2}`, `{"0.1":"NaN","+Inf":2}`, `{"bad":1,"+Inf":1}`, `{"1e308":10,"+Inf":10}`} {
		if got := warmTokenMedian(json.RawMessage(raw)); got != 0 {
			t.Errorf("%s: %g", raw, got)
		}
	}
}
