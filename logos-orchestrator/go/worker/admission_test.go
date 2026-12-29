package worker

import (
	"encoding/json"
	"testing"
	"time"
)

func TestWarmBookingsStayBoundedAcrossStatusReports(t *testing.T) {
	for _, tc := range []struct {
		name               string
		replicas, parallel int
	}{
		{"high advertised parallelism", 2, 500},
		{"repeated reports", 1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(time.Minute)
			s := &session{Snapshot: Snapshot{Provider: 7, HasStatus: true, Heartbeat: time.Now()}}
			r.sessions[7] = s
			lanes := []map[string]any{
				{"lane_id": "failed", "model": "m", "runtime_state": "error"},
				{"lane_id": "stopped", "model": "m", "runtime_state": "stopped"},
				{"lane_id": "other", "model": "peer", "runtime_state": "loaded"},
			}
			for _, id := range []string{"a", "b"}[:tc.replicas] {
				lanes = append(lanes, map[string]any{"lane_id": id, "model": "m", "runtime_state": "loaded", "num_parallel": tc.parallel})
			}
			runtime := coldRuntime(t, map[string]any{"lanes": lanes})
			report := func() {
				if err := r.receive(s, Frame{Type: "status", Runtime: runtime}); err != nil {
					t.Fatal(err)
				}
			}
			book := func(model string) *WarmLease { return r.acquireWarmLocked([]int64{7}, model, 1, 0, nil) }
			var first *WarmLease
			for i := range 200 * tc.replicas {
				if i%tc.parallel == 0 {
					report()
				}
				l := book("m")
				if l == nil {
					t.Fatalf("reservation %d refused before the per-model limit", i+1)
				}
				if i == 0 {
					first = l
				}
			}
			report()
			if book("m") != nil {
				t.Fatal("fresh status allowed bookings past the in-flight limit")
			}
			debug := r.debugModel(s, nil, "m", ownership{}, false)
			admission := debug["admission"].(map[string]any)
			if debug["max_capacity"] != 200*tc.replicas || admission["can_admit"] != false || admission["reason"] != "worker_capacity" {
				t.Fatal("reported admission disagrees with the booking limit", debug)
			}
			if book("peer") == nil {
				t.Fatal("model exhausted an unrelated model's capacity")
			}
			first.Release()
			if book("m") == nil || book("m") != nil {
				t.Fatal("a completed request should restore exactly one slot")
			}
		})
	}
}

func TestReadinessRespectsModelAndLaneReservations(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 7, ID: "worker", HasStatus: true, Heartbeat: time.Now()}}
	s.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[
		{"lane_id":"a","model":"m","runtime_state":"loaded"},
		{"lane_id":"b","model":"peer","runtime_state":"loaded"}]`)})
	r.sessions[7] = s
	hold, err := r.ReserveBenchmark(7, s.ID, "m", -3, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(model string, want bool) {
		t.Helper()
		if _, ok := r.ReadinessFor(7, model); ok != want {
			t.Errorf("model %s readiness = %t, want %t", model, ok, want)
		}
	}
	check("m", false)
	check("peer", true)
	if err := hold.Pin("b"); err != nil {
		t.Fatal(err)
	}
	check("peer", false)
	hold.Release()
	check("m", true)
	check("peer", true)
	r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "*"})
	check("m", false)
	check("peer", false)
}

func TestColdReadinessRejectsReservedDestination(t *testing.T) {
	r, s, _ := residentRegistry(t, coldFixture())
	p := s.coldPlan("org/model")
	if p == nil {
		t.Fatal("missing cold placement")
	}
	r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "another", Lane: p.lane})
	if _, ok := r.ReadinessFor(7, "org/model"); ok {
		t.Fatal("reserved cold target lane advertised to production")
	}
	r.SetBenchmarkJournal(3, JournalHold{})
	if _, ok := r.ReadinessFor(7, "org/model"); !ok {
		t.Fatal("released target lane remained unavailable")
	}
}

func TestReservedWarmLaneDoesNotPreventColdPlacementOnPeer(t *testing.T) {
	r, peer, _ := residentRegistry(t, coldFixture())
	model := "org/model"
	// Isolate the lane reservation. A queued request can justify a second copy.
	delete(r.warmQueue, model)
	held := &session{Snapshot: Snapshot{Provider: 8, HasStatus: true, Heartbeat: time.Now(), Capabilities: []string{model}}}
	held.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"held","model":"org/model","runtime_state":"loaded"}]`)})
	r.sessions[held.Provider] = held
	r.SetBenchmarkJournal(3, JournalHold{Provider: held.Provider, Model: "another", Lane: "held"})
	providers := []int64{held.Provider, peer.Provider}
	if chosen, plan := r.coldCandidateLocked(model, providers, nil); chosen != peer || plan == nil {
		t.Fatal("a reserved lane suppressed the permitted peer's cold load")
	}
	r.SetBenchmarkJournal(3, JournalHold{})
	if chosen, plan := r.coldCandidateLocked(model, providers, nil); chosen != nil || plan != nil {
		t.Fatal("an available warm lane should prevent a duplicate load")
	}
}

func TestSchedulerPublishesLiveHoldsSeparatelyFromEngineHeadroom(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 7, ID: "worker", HasStatus: true, Heartbeat: time.Now()}}
	s.Runtime = map[string]json.RawMessage{"lanes": json.RawMessage(`[
		{"lane_id":"a","model":"m","runtime_state":"loaded","num_parallel":2},
		{"lane_id":"b","model":"peer","runtime_state":"loaded","num_parallel":3},
		{"lane_id":"c","model":"peer","runtime_state":"loaded","num_parallel":4}]`)}
	s.warm.observe(s.Runtime)
	r.sessions[7] = s
	model, peer := "m", "peer"
	id, other := int64(1), int64(2)
	rows := []placementRow{{provider: 7, model: &id, modelName: &model}, {provider: 7, model: &other, modelName: &peer}}
	check := func(modelID int64, reserved bool, headroom int) {
		t.Helper()
		view := r.debugState(rows, "simple")["logosnode"].(map[string]any)
		m := view["providers"].(map[int64]*providerDebug)[7].Models[modelID]
		if m["benchmark_reserved"] != reserved || m["admission"].(map[string]any)["batch_limit"] != headroom {
			t.Errorf("model %d expected reserved=%v and batch_limit=%d, got %v", modelID, reserved, headroom, m)
		}
	}
	hold, err := r.ReserveBenchmark(7, s.ID, model, -3, nil)
	if err != nil {
		t.Fatal(err)
	}
	check(id, true, 2)
	check(other, false, 7)
	if err := hold.Pin("b"); err != nil {
		t.Fatal(err)
	}
	check(other, false, 4)
	hold.Release()
	check(id, false, 2)
	check(other, false, 7)
	r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "*"})
	check(id, true, 2)
	check(other, true, 7)
}
