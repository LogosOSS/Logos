package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// Use the same state transitions as the socket reader, without an external
// worker. Closing the transport is a separate concern.
func snapshotSession(t *testing.T, r *Registry, name string) *session {
	t.Helper()
	s, err := r.attach(t.Context(), nil, Admission{Provider: 7, Worker: name, Capabilities: []string{"resident", "org/model"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.stop(ErrOffline) })
	return s
}

func TestRuntimeSnapshotTracksSessionAndRejectsLateFrames(t *testing.T) {
	r := NewRegistry(time.Minute)
	checkAbsent := func() {
		t.Helper()
		if snap, err := r.Snapshot(7); !errors.Is(err, ErrOffline) || snap.ID != "" {
			t.Fatalf("absent provider: %+v %v", snap, err)
		}
	}
	checkAbsent()
	old := snapshotSession(t, r, "first")
	empty, err := r.Snapshot(7)
	if err != nil || empty.HasStatus || len(empty.Runtime) != 0 || len(empty.Events) != 0 {
		t.Fatal("dirty initial session", err)
	}
	if err = r.receive(old, Frame{Type: "status", Runtime: coldRuntime(t, residentFixture())}); err != nil {
		t.Fatal(err)
	}
	before, err := r.Snapshot(7)
	if err != nil || !before.HasStatus || len(before.Runtime["lanes"]) == 0 || empty.HasStatus || len(empty.Runtime) != 0 {
		t.Fatal("runtime replacement changed a previous snapshot", err)
	}
	for range 2 {
		again, err := r.Snapshot(7)
		if err != nil || len(again.Runtime["lanes"]) == 0 || &before.Runtime["lanes"][0] != &again.Runtime["lanes"][0] {
			t.Fatal("stable runtime payload was rebuilt")
		}
	}

	r.mu.Lock()
	r.disconnectLocked(old)
	r.mu.Unlock()
	checkAbsent()
	current := snapshotSession(t, r, "second")
	if err = r.receive(old, Frame{Type: "status", Runtime: coldRuntime(t, simpleFixture())}); err != nil {
		t.Fatal(err)
	}
	fresh, err := r.Snapshot(7)
	if err != nil || fresh.ID != current.ID || fresh.ID == before.ID || fresh.Worker != "second" ||
		fresh.HasStatus || len(fresh.Runtime) != 0 || len(fresh.Events) != 0 {
		t.Fatal("new session inherited the old runtime", err)
	}
}

func TestSnapshotEventsSurviveCallerEditsAndRollover(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := snapshotSession(t, r, "fixture")
	send := func(i int) {
		t.Helper()
		if e := r.receive(s, Frame{Type: "event", Event: json.RawMessage(fmt.Sprintf(`{"seq":%d}`, i))}); e != nil {
			t.Fatal(e)
		}
	}
	send(1)
	first, err := r.Snapshot(7)
	if err != nil || len(first.Events) != 1 || string(first.Events[0]) != `{"seq":1}` {
		t.Fatal("event was not visible", err)
	}
	first.Events[0] = nil
	first.Events = append(first.Events, json.RawMessage(`{"forged":true}`))
	for i := 2; i <= 500; i++ {
		send(i)
	}
	full, err := r.Snapshot(7)
	if err != nil || len(full.Events) != 500 || string(full.Events[0]) != `{"seq":1}` || string(full.Events[1]) != `{"seq":2}` {
		t.Fatal("caller changed live history", err)
	}
	send(501)
	latest, err := r.Snapshot(7)
	if err != nil || len(latest.Events) != 500 || string(latest.Events[0]) != `{"seq":2}` || string(latest.Events[499]) != `{"seq":501}` {
		t.Fatal("latest history is missing the new event", err)
	}
	if string(full.Events[0]) != `{"seq":1}` || string(full.Events[499]) != `{"seq":500}` {
		t.Fatal("rollover changed an earlier snapshot")
	}
}

func TestStatusRevisionControlsSchedulerSignals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := residentRegistry(t, simpleFixture())
		r.warmQueue = nil
		status := func(active int) {
			t.Helper()
			fixture := simpleFixture()
			row := fixture["lanes"].([]any)[0].(map[string]any)
			row["num_parallel"] = 1
			row["active_requests"] = active
			row["backend_metrics"] = map[string]any{"e2e_latency_p50_seconds": 2}
			if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, fixture)}); err != nil {
				t.Fatal(err)
			}
		}
		check := func(active int) {
			t.Helper()
			if len(s.residency.rows) != 1 || signalNumber(s.residency.rows[0].Active) != float64(active) {
				t.Fatal("stale lane signals")
			}
			_, rank := r.bestWarmLocked([]int64{s.Provider}, "resident", 0, 0, nil)
			ready, ok := r.ReadinessFor(s.Provider, "resident")
			if !ok || rank.occupancy != float64(active) || ready.Queue != 2*float64(active-1) {
				t.Fatalf("active=%d rank=%+v readiness=%+v", active, rank, ready)
			}
		}
		status(1)
		check(1)
		initial, err := r.Snapshot(s.Provider)
		if err != nil {
			t.Fatal(err)
		}
		plan := s.coldPlan("org/model")
		if plan == nil {
			t.Fatal("missing cold placement")
		}
		lane := &s.residency.rows[0]
		for _, frame := range []Frame{{Type: "event", Event: json.RawMessage(`{"seq":1}`)}, {Type: "heartbeat"}} {
			time.Sleep(time.Second)
			if err := r.receive(s, frame); err != nil {
				t.Fatal(err)
			}
			current, err := r.Snapshot(s.Provider)
			if err != nil || !current.Heartbeat.Equal(time.Now()) || !current.Heartbeat.After(initial.Heartbeat) || len(current.Events) != 1 {
				t.Fatal("stale heartbeat or event", err)
			}
			check(1)
			if &s.residency.rows[0] != lane || s.coldPlan("org/model") != plan {
				t.Fatal("rebuilt scheduler state within a single revision")
			}
		}
		status(5)
		check(5)
		if next := s.coldPlan("org/model"); next == nil || next == plan || &s.residency.rows[0] == lane || signalNumber(lane.Active) != 1 {
			t.Fatal("new status did not replace the complete view")
		}
	})
}

func TestColdCacheOnlyTracksAnnouncedModels(t *testing.T) {
	r, s, _ := residentRegistry(t, coldFixture())
	s.Capabilities = nil
	r.warmQueue = nil
	for i := range 1024 {
		if _, ok := r.ReadinessFor(s.Provider, fmt.Sprintf("unknown-%d", i)); ok {
			t.Fatal("unannounced model admitted")
		}
	}
	const model = "org/model"
	if _, ok := r.ReadinessFor(s.Provider, model); ok {
		t.Fatal("unannounced model admitted")
	}
	if n := len(s.coldCache.plans); n != 0 {
		t.Errorf("%d unknown names retained until the next status", n)
	}
	if err := r.receive(s, Frame{Type: "hello", Capabilities: []string{model}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.ReadinessFor(s.Provider, model); !ok {
		t.Error("a miss hid a newly announced model")
	}
}

func TestColdCacheDropsPlansForWithdrawnModels(t *testing.T) {
	r, s, _ := residentRegistry(t, coldFixture())
	r.warmQueue = nil
	const model = "org/model"
	if _, ok := r.ReadinessFor(s.Provider, model); !ok {
		t.Fatal("missing initial placement")
	}
	if err := r.receive(s, Frame{Type: "hello", Capabilities: []string{}}); err != nil {
		t.Fatal(err)
	}
	if len(s.coldCache.plans) != 0 {
		t.Error("retained placement after withdrawal")
	}
	if _, ok := r.ReadinessFor(s.Provider, model); ok {
		t.Error("a withdrawn model retained its cached placement")
	}
}
