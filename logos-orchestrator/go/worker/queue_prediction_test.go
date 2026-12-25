package worker

import (
	"context"
	"testing"
	"time"
)

func sleepingPeer() map[string]any {
	f := coldFixture()
	f["lanes"] = []any{map[string]any{"lane_id": "sleeper", "model": "org/model", "runtime_state": "sleeping", "sleep_state": "sleeping", "gpu_devices": "1,2"}}
	return f
}

func TestQueueColdPredictionFollowsFastestEligiblePeer(t *testing.T) {
	warm := residentFixture()
	row := warm["lanes"].([]any)[0].(map[string]any)
	row["model"] = "org/model"
	row["backend_metrics"] = map[string]int{"queue_waiting": 2}
	for _, tc := range []struct {
		tier  string
		first map[string]any
		wait  float64
		cold  bool
	}{
		{"sleeping", sleepingPeer(), 70, true},
		{"sleeping", sleepingPeer(), 2, false},
		{"warm", warm, 70, true},
		{"warm", warm, 2, false},
	} {
		r, a, _ := residentRegistry(t, tc.first)
		_, b, _ := residentRegistry(t, coldFixture())
		b.Provider = 8
		r.sessions[8] = b
		r.planner.mode = "demand"
		r.planner.ettft = true
		r.planner.coldTenure = 15 * time.Second
		r.planner.tenure = 5 * time.Second
		r.warmQueue = nil
		r.latency = map[latencyKey]latencyValue{
			{"org/model", a.Provider, "ttft"}: {tc.wait, 1},
			{"org/model", b.Provider, "cold"}: {20, 1},
		}
		ctx, cancel := context.WithCancel(t.Context())
		w := &warmWaiter{ctx: ctx, providers: []int64{7, 8}}
		stateA, okA := r.ReadinessFor(a.Provider, "org/model")
		stateB, okB := r.ReadinessFor(b.Provider, "org/model")
		if !okA || !okB || stateA.Tier != tc.tier || stateB.Tier != "cold" || (stateB.Seconds < stateA.Seconds) != tc.cold {
			cancel()
			t.Fatalf("unexpected peer predictions A=%+v B=%+v", stateA, stateB)
		}
		r.enqueueWarm("org/model", w)
		if w.coldAtQueue != tc.cold {
			t.Errorf("%s %.1fs, cold %.1fs: coldAtQueue=%v", stateA.Tier, stateA.Seconds, stateB.Seconds, w.coldAtQueue)
		}
		for _, id := range w.providers {
			if (r.laneTenure(id, "org/model") == 15*time.Second) != tc.cold {
				t.Errorf("wrong tenure on peer %d", id)
			}
		}
		if r.laneTenure(9, "org/model") != 5*time.Second || r.laneTenure(7, "other") != 5*time.Second {
			t.Error("extended tenure outside the caller's scope")
		}
		cancel()
		if r.laneTenure(7, "org/model") != 5*time.Second || r.laneTenure(8, "org/model") != 5*time.Second {
			t.Fatal("abandoned prediction retained protection")
		}
	}
}

func TestQueueMultiModelCapsEstimateBeforeWarmPrefixCredit(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.planner.mode = "demand"
	r.planner.ettft = true
	for _, tc := range []struct {
		tier      string
		preferred int64
		want      int64
	}{
		{"warm", 1, 1}, {"warm", 0, 2}, {"sleeping", 1, 2},
	} {
		estimates := map[int64]Readiness{1: {Tier: tc.tier, Seconds: 80}, 2: {Tier: "cold", Seconds: 50}}
		w := &warmWaiter{providers: []int64{2, 1}, preferred: tc.preferred, peers: PeerRouting{QueueEstimates: estimates, MultipleModels: true}}
		cold := r.coldQueuePrediction("target", w)
		if w.predictedProvider != tc.want || cold != (tc.want == 2) {
			t.Errorf("%+v: provider=%d cold=%v", tc, w.predictedProvider, cold)
		}
	}
}
