package worker

import (
	"encoding/json"
	"testing"
	"testing/synctest"
)

func TestQueuedPredictionSurvivesDispatchOnAnotherPeer(t *testing.T) {
	for _, mode := range []string{"demand", "lru", "simple"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := peerFixture(t, mode)
				r.sessions[1].warm.lanes = nil
				r.sessions[2].warm.lanes = nil
				estimates := map[int64]Readiness{1: {Tier: "cold_reclaim", Seconds: 12, Warmth: -1}}
				if mode != "simple" {
					estimates[2] = Readiness{Tier: "warm", Seconds: 30}
				}
				result := make(chan *WarmLease, 1)
				go func() {
					l, err := r.AcquireQueued(t.Context(), []int64{1, 2}, "m", 1, QueuePriority{}, PeerRouting{QueueEstimates: estimates})
					if err != nil {
						t.Error(err)
					}
					result <- l
				}()
				synctest.Wait()
				if _, n := r.QueueDepth("m"); n != 1 {
					t.Fatal("request did not wait")
				}
				r.mu.Lock()
				serving := r.sessions[2]
				serving.Runtime["devices"] = json.RawMessage(`{"telemetry_available":true,"free_memory_mb":4096}`)
				serving.warm.observe(serving.Runtime)
				r.wakeScheduler()
				r.mu.Unlock()
				lease := <-result
				if lease == nil {
					t.Fatal("no lease")
				}
				defer lease.Release()
				if lease.Provider != 2 || lease.PredictedProvider != 1 {
					t.Fatalf("dispatch=%d, predicted=%d", lease.Provider, lease.PredictedProvider)
				}
				if lease.UtilizationAtArrival != nil {
					t.Fatal("queue dispatch reported a later booking count as arrival utilization")
				}
				if mb := lease.AvailableVRAMMB(8192); mb == nil || *mb != 4096 {
					t.Fatal("missing VRAM from the worker selected at dispatch")
				}
			})
		})
	}
}

func TestQueuedPredictionNeverExtendsProviderScope(t *testing.T) {
	r := peerFixture(t, "demand")
	w := &warmWaiter{ctx: t.Context(), providers: []int64{2}, peers: PeerRouting{QueueEstimates: map[int64]Readiness{1: {Seconds: 1, Tier: "cold"}, 2: {Seconds: 22, Tier: "warm"}}}}
	r.enqueueWarm("m", w)
	r.dispatchWarm("m")
	if w.lease == nil {
		t.Fatal("no lease")
	}
	defer w.lease.Release()
	if w.lease.Provider != 2 || w.lease.PredictedProvider == 1 {
		t.Fatal("pinned deployment changed")
	}
}
