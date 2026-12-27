package nightly

import (
	"testing"
	"time"
)

func TestFrozenThroughputMatchesConcurrentGuideLLMIntervals(t *testing.T) {
	start := time.Unix(1, 0)
	overlapping := replaySample{Start: start, Content: true, TTFT: .25, Last: .75, Iterations: 2, Tokens: 4, Latency: 1}
	first := replaySample{Start: start, Content: true, Last: .8, Iterations: 1, Tokens: 4, Latency: 1}
	next := first
	next.Last += .00005
	// GuideLLM 0.8.1 rate_distribution_from_timings on a one-second window.
	for _, tc := range []struct {
		events []replaySample
		p50    float64
	}{{[]replaySample{overlapping, overlapping}, 16.0 / 3}, {[]replaySample{first, next}, 0}} {
		report := replayTokenRates(tc.events, start, start.Add(time.Second))
		stats := obj(report["successful"])
		if stats["mean"] != 8.0 || stats["count"] != int64(8) || stats["min"] != 0.0 || stats["max"] != 16.0 || sub(stats, "percentiles", "p50") != tc.p50 || sub(stats, "percentiles", "p95") != 16.0 || sub(report, "incomplete", "count") != int64(0) {
			t.Fatal(report)
		}
	}
	stats := obj(distribution([]float64{1, 1, 1, 3, 4, 9})["successful"])
	if sub(stats, "percentiles", "p50") != 1.0 || sub(stats, "percentiles", "p999") != 9.0 || stats["mode"] != 1.0 {
		t.Fatal(stats)
	}
}
