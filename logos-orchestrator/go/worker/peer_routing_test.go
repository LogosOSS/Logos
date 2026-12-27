package worker

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// All providers can serve the same authorized model at the same time.
func peerFixture(t *testing.T, mode string) *Registry {
	t.Helper()
	t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	t.Setenv("LOGOS_PREFIX_AFFINITY_ENABLED", "true")
	r := NewRegistry(time.Minute)
	r.latency = map[latencyKey]latencyValue{}
	for id, weight := range map[int64]string{1: "100", 2: "300"} {
		s := &session{Snapshot: Snapshot{Provider: id, Heartbeat: time.Now(), HasStatus: true, Capabilities: []string{"m"}}}
		s.Runtime = map[string]json.RawMessage{
			"gpu_performance_score": json.RawMessage(weight),
			"lanes":                 json.RawMessage(fmt.Sprintf(`[{"lane_id":"lane-%d","model":"m","runtime_state":"loaded","num_parallel":4}]`, id)),
		}
		s.warm.observe(s.Runtime)
		r.sessions[id] = s
	}
	return r
}

func TestSimplePrefixRespectsFairTurns(t *testing.T) {
	r := peerFixture(t, "simple")
	s := r.sessions[1]
	s.Runtime["lanes"] = json.RawMessage(`[{"lane_id":"lane-1","model":"m","runtime_state":"loaded","num_parallel":4},{"lane_id":"lane-3","model":"m","runtime_state":"loaded","num_parallel":4}]`)
	s.warm.observe(s.Runtime)
	payload := map[string]any{"prompt": strings.Repeat("shared prompt ", 180)}
	ctx := r.WithPrefix(t.Context(), 42, 1, payload)
	r.prefix.record(prefixKeys(42, 1, payload), 2, time.Now())
	assignments := map[string]int{}
	for i := range 30 {
		lease, err := r.AcquireWarm(ctx, []int64{1, 2}, "m", 1)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && lease.Provider != 2 {
			t.Fatal("cached peer did not win the initial tie")
		}
		assignments[lease.Lane]++
		lease.Release()
		for _, s := range r.sessions {
			s.warm.observe(s.Runtime)
		}
	}
	for _, lane := range []string{"lane-1", "lane-2", "lane-3"} {
		if assignments[lane] != 10 {
			t.Fatalf("expected ten requests per ready lane, got %v", assignments)
		}
	}
}

func TestPeerWaitAboveNormalizationHorizon(t *testing.T) {
	for _, mode := range []string{"simple", "demand", "lru"} {
		t.Run(mode, func(t *testing.T) {
			r := peerFixture(t, mode)
			r.latency[latencyKey{"m", 1, "ttft"}] = latencyValue{600, 1}
			r.latency[latencyKey{"m", 2, "ttft"}] = latencyValue{61, 1}
			lease, err := r.AcquireWarm(t.Context(), []int64{1, 2}, "m", 1)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			want := int64(2)
			if mode == "simple" {
				want = 1
			}
			if lease.Provider != want {
				t.Fatalf("expected worker %d, got %d", want, lease.Provider)
			}
		})
	}
}

func TestPeerTiesUseGPUWeights(t *testing.T) {
	r := peerFixture(t, "demand")
	// A second lane on one worker must not multiply its declared GPU weight.
	s := r.sessions[1]
	s.Runtime["lanes"] = json.RawMessage(`[{"lane_id":"lane-1","model":"m","runtime_state":"loaded"},{"lane_id":"lane-3","model":"m","runtime_state":"loaded"}]`)
	s.warm.observe(s.Runtime)
	n := 0
	for range 6000 {
		lease, err := r.AcquireWarm(t.Context(), []int64{1, 2}, "m", 1)
		if err != nil {
			t.Fatal(err)
		}
		if lease.Provider == 2 {
			n++
		}
		lease.Release()
	}
	if n < 4200 || n > 4800 {
		t.Fatalf("expected three quarters of bookings on the higher-weight peer, got %d/6000", n)
	}
}

func TestPeerWeightFallbackAndDisabledWaitCorrection(t *testing.T) {
	r := peerFixture(t, "demand")
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "false")
	r.planner = newResidencyPolicy()
	r.latency[latencyKey{"m", 1, "ttft"}] = latencyValue{600, 1}
	s := r.sessions[1]
	for raw, want := range map[string]float64{"": 100, "null": 100, "0": 100, "-5": 100, `"bad"`: 100, `"45"`: 45} {
		s.Runtime["gpu_performance_score"] = json.RawMessage(raw)
		p := r.forecast(s, "m", 0, PeerRouting{Completion: true})
		if p.weight != want || p.wait != 0 {
			t.Errorf("score %q, got %+v", raw, p)
		}
	}
}

func TestPeerCompletionPrefersIdleOnlyWithinTenPercent(t *testing.T) {
	for service, want := range map[float64]int64{11: 2, 11.1: 1} {
		peers := []readyPeer{
			{id: 1, weight: 100, service: 10, work: 1},
			{id: 2, weight: 100, service: service, work: 1, idle: true},
		}
		if got := pickPeer(peers, true); got != want {
			t.Errorf("idle service %v, got %d, want %d", service, got, want)
		}
	}
}

func TestPeerCompletionAndFirstTokenUseDifferentSignals(t *testing.T) {
	r := peerFixture(t, "lru")
	r.latency[latencyKey{"m", 1, "e2e"}] = latencyValue{120, 1}
	r.latency[latencyKey{"m", 2, "e2e"}] = latencyValue{5, 1}
	r.latency[latencyKey{"m", 2, "prefill_per_token"}] = latencyValue{0.01, 1}
	for _, tc := range []struct {
		completion bool
		providers  []int64
		want       int64
	}{
		{true, []int64{1, 2}, 2},
		{false, []int64{2, 1}, 1},
		{true, []int64{1}, 1},
	} {
		options := PeerRouting{PromptTokens: 200, Completion: tc.completion}
		got, err := r.AcquireQueued(t.Context(), tc.providers, "m", 600, QueuePriority{Value: 5}, options)
		if err != nil {
			t.Fatal(err)
		}
		if got.Provider != tc.want {
			t.Fatalf("request %+v: expected worker %d, got %d", tc, tc.want, got.Provider)
		}
		got.Release()
	}
}

func TestClassifiedPeerPrefixBonusIsBounded(t *testing.T) {
	r := peerFixture(t, "demand")
	payload := map[string]any{"input": strings.Repeat("shared prompt ", 180)}
	ctx := r.WithPrefix(t.Context(), 42, 1, payload)
	for _, tc := range []struct {
		classified bool
		delay      float64
		want       int64
	}{
		{true, 1, 2}, {true, 1, 2}, {true, 20, 1}, {false, 1, 1},
	} {
		r.prefix.record(prefixKeys(42, 1, payload), 2, time.Now())
		r.latency[latencyKey{"m", 2, "ttft"}] = latencyValue{tc.delay, 1}
		lease, err := r.AcquireQueued(ctx, []int64{1, 2}, "m", 1, QueuePriority{Value: 5}, PeerRouting{MultipleModels: tc.classified})
		if err != nil {
			t.Fatal(err)
		}
		if lease.Provider != tc.want {
			t.Fatalf("request %+v: expected worker %d, got %d", tc, tc.want, lease.Provider)
		}
		lease.Release()
	}
}

func TestPeerCompletionAccountsForNewBookingsAndUnavailableLanes(t *testing.T) {
	r := peerFixture(t, "demand")
	r.latency[latencyKey{"m", 1, "e2e"}] = latencyValue{10, 1}
	opts := PeerRouting{Completion: true}
	acquire := func() *WarmLease {
		lease, err := r.AcquireQueued(t.Context(), []int64{1, 2}, "m", 1, QueuePriority{Value: 5}, opts)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	first := acquire()
	second := acquire()
	if first.Provider == second.Provider {
		t.Fatal("fresh booking was treated as an idle worker")
	}
	first.Release()
	second.Release()
	r.sessions[2].calibrating = true
	next := acquire()
	defer next.Release()
	if next.Provider != 1 {
		t.Fatal("calibrating peer was selected")
	}
}
