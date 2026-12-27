package worker

import "testing"

func TestCompletionIncludesOrchestratorQueue(t *testing.T) {
	r := peerFixture(t, "demand")
	r.latency[latencyKey{"m", 1, "e2e"}] = latencyValue{20, 1}
	r.latency[latencyKey{"m", 1, "ttft"}] = latencyValue{8, 1}
	r.warmQueue = make(map[string][]*warmWaiter)
	for range 3 {
		r.warmQueue["m"] = append(r.warmQueue["m"], &warmWaiter{ctx: t.Context(), providers: []int64{1}})
	}
	p := r.forecast(r.sessions[1], "m", 0, PeerRouting{Completion: true, ahead: map[int64]int{1: r.providerQueueDepth(1, "m")}})
	if p.wait != 23 {
		t.Fatalf("expected 15 s queue plus 8 s TTFT, got %+v", p)
	}
	peers := []readyPeer{p}
	completionTimes(peers)
	if peers[0].wait != 35 {
		t.Fatalf("expected 15 s queue plus 20 s completion, got %v", peers[0].wait)
	}
}

func TestBlockedQueueRetainsPeerRanking(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		r := peerFixture(t, "demand")
		r.latency[latencyKey{"m", 1, "ttft"}] = latencyValue{600, 1}
		r.latency[latencyKey{"m", 2, "ttft"}] = latencyValue{61, 1}
		if blocked {
			r.warmQueue = map[string][]*warmWaiter{"m": {{ctx: t.Context(), providers: []int64{3}, priority: QueuePriority{Value: 5}}}}
		}
		got, err := r.AcquireWarm(t.Context(), []int64{1, 2}, "m", 1)
		if err != nil {
			t.Fatal(err)
		}
		got.Release()
		if got.Provider != 2 {
			t.Errorf("blocked=%v, selected peer %d despite 600s vs 61s", blocked, got.Provider)
		}
	}
}
