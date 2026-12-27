package worker

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func idlePressureFixture(t *testing.T, sleeping bool) (*Registry, *session, time.Time) {
	t.Helper()
	f := residentFixture()
	lanes := f["lanes"].([]any)
	l := lanes[0].(map[string]any)
	l["host_ram_mb"] = 5000
	if sleeping {
		l["sleep_state"], l["runtime_state"] = "sleeping", "sleeping"
	}
	p := f["model_profiles"].(map[string]any)["resident"].(map[string]any)
	p["host_ram_residual_mb"], p["sleep_l1_transient_host_ram_mb"], p["sleep_l2_transient_host_ram_mb"] = 40000, 2000, 45000
	f["host_memory"] = map[string]any{"source": "proc-meminfo", "available_mb": 30000}
	f["lanes"] = append(lanes, map[string]any{"lane_id": "other", "model": "second", "runtime_state": "loaded", "sleep_state": "unsupported", "lane_config": map[string]any{"model": "second", "vllm": true}})
	r, s, now := residentRegistry(t, f)
	r.warmQueue = nil
	r.planner.idle = time.Minute
	if sleeping {
		s.residency.ages["main"].sleepSince = now.Add(-25 * time.Hour)
	}
	r.coldApply = false
	return r, s, now
}

func TestIdlePressureDispatch(t *testing.T) {
	for _, tc := range []struct{ sleeping, apply bool }{{false, false}, {true, true}} {
		synctest.Test(t, func(t *testing.T) {
			apply := tc.apply
			r, s, now := idlePressureFixture(t, tc.sleeping)
			r.planner.mode = "simple"
			r.coldApply = apply
			if apply {
				delete(s.actions, "delete_lane")
				s.actions["apply_lanes"] = true
			}
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			s.life = ctx
			s.pending = make(map[string]pendingCommand)
			s.writing = make(chan struct{}, 1)
			h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
			peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.CloseNow()
			defer s.conn.CloseNow()
			r.mu.Lock()
			r.residencyCycle(s, now)
			planned := s.residency.action
			r.mu.Unlock()
			if planned == nil {
				t.Fatal("low host RAM left an idle lane in place")
			}
			var msg struct {
				ID     string `json:"cmd_id"`
				Action string
				Params map[string]json.RawMessage
			}
			if err := wsjson.Read(ctx, peer, &msg); err != nil {
				t.Fatal(err)
			}
			if apply {
				var left []coldLane
				if msg.Action != "apply_lanes" || json.Unmarshal(msg.Params["lanes"], &left) != nil || len(left) != 1 || left[0].ID != "other" {
					t.Fatal(msg)
				}
			} else if msg.Action != "delete_lane" || string(msg.Params["lane_id"]) != `"main"` {
				t.Fatal(msg)
			}
			if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: true}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if !s.residency.blocked("main") {
				t.Fatal("released before status confirmed removal")
			}
			rt := s.Runtime
			rt["lanes"] = json.RawMessage(`[{"lane_id":"other","model":"second","runtime_state":"loaded"}]`)
			if err := r.receive(s, Frame{Type: "status", Runtime: rt}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if s.residency.mutating() || !s.residency.retry["main"].IsZero() {
				t.Fatal("removal was not confirmed")
			}
		})
	}
}

func TestIdleBookingSurvivesMissingReplica(t *testing.T) {
	for _, sleeping := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			r, s, now := idleFixture(t, sleeping)
			r.warmQueue = nil
			r.planner.mode = "simple"
			r.planner.replicate = false
			s.life = t.Context()
			r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return false, nil })
			if sleeping {
				s.residency.ages["main"].sleepSince = now.Add(-25 * time.Hour)
			}
			s.warm.turns["main"] = 1
			lease := r.acquireWarmLocked([]int64{7}, "resident", 5, 0, nil)
			if lease == nil || lease.Lane != "replica" {
				t.Fatal(lease)
			}
			rt := maps.Clone(s.Runtime)
			var lanes []map[string]any
			if e := json.Unmarshal(rt["lanes"], &lanes); e != nil {
				t.Fatal(e)
			}
			remaining, err := json.Marshal([]any{lanes[0], lanes[2]})
			if err != nil {
				t.Fatal(err)
			}
			rt["lanes"] = remaining
			time.Sleep(7 * time.Second)
			if e := r.receive(s, Frame{Type: "status", Runtime: rt}); e != nil {
				t.Fatal(e)
			}
			cycle := func() *residencyAction {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.residencyCycle(s, time.Now())
				return s.residency.action
			}
			if a := cycle(); a != nil {
				t.Errorf("sleeping=%v, unexpected plan despite booking: %+v", sleeping, a)
				synctest.Wait()
				return
			}
			lease.Release()
			time.Sleep(7 * time.Second)
			if a := cycle(); a == nil || a.lane != "main" {
				t.Fatal(a)
			}
			synctest.Wait()
		})
	}
}

func TestIdlePressureRechecksBeforeRemoval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Registry, *session)
		next   string
	}{
		{"memory recovered", func(_ *Registry, s *session) {
			s.Runtime["host_memory"] = json.RawMessage(`{"source":"proc-meminfo","available_mb":39096}`)
		}, "sleep_lane"},
		{"missing value", func(_ *Registry, s *session) { s.Runtime["host_memory"] = json.RawMessage(`{"source":"proc-meminfo"}`) }, "sleep_lane"},
		{"no measurement", func(_ *Registry, s *session) {
			s.Runtime["host_memory"] = json.RawMessage(`{"source":"unavailable","available_mb":0}`)
		}, "sleep_lane"},
		{"unknown source", func(_ *Registry, s *session) {
			s.Runtime["host_memory"] = json.RawMessage(`{"source":"other","available_mb":0}`)
		}, "sleep_lane"},
		{"unsupported stop", func(_ *Registry, s *session) { delete(s.actions, "delete_lane") }, ""},
		{"unsupported replacement", func(r *Registry, _ *session) { r.coldApply = true }, ""},
		{"static", func(_ *Registry, s *session) { s.residency.rows[0].Static = true }, ""},
		{"last lane", func(_ *Registry, s *session) { s.residency.rows = s.residency.rows[:1] }, ""},
		{"new use", func(_ *Registry, s *session) { s.residency.recordUse("main", time.Now()) }, ""},
		{"waiting", func(r *Registry, _ *session) {
			r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
		}, ""},
		{"lock", func(_ *Registry, s *session) { s.lockUpdates = map[string]lockRevision{"main": {held: true}} }, ""},
		{"benchmark", func(r *Registry, _ *session) { r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "resident"}) }, ""},
		{"replacement during other benchmark", func(r *Registry, s *session) {
			r.coldApply = true
			s.actions["apply_lanes"] = true
			r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "second"})
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, now := idlePressureFixture(t, false)
			a := r.idleSleep(s, now)
			if a == nil || a.command != "delete_lane" {
				t.Fatal("expected removal", a)
			}
			s.residency.action = a
			tc.change(r, s)
			if r.needResidency(s, a) {
				t.Fatal("stale removal accepted")
			}
			next := r.idleSleep(s, time.Now())
			if tc.next == "" && next != nil || tc.next != "" && (next == nil || next.command != tc.next) {
				t.Fatalf("got %+v, want %q", next, tc.next)
			}
		})
	}
}
