package worker

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func residentFixture() map[string]any {
	f := coldFixture()
	f["gpu_devices"] = "0"
	f["devices"].(map[string]any)["free_memory_mb"] = 3000
	f["devices"].(map[string]any)["devices"] = []any{map[string]any{"health": "ok", "memory_total_mb": 24000, "memory_free_mb": 3000, "extra": map[string]int{"index": 0}}}
	f["startup_gmu_by_model"] = map[string]any{"org/model": map[string]any{"gpu_memory_utilization": .65}}
	f["model_profiles"] = map[string]any{"org/model": map[string]any{"engine": "vllm", "residency_source": "calibrated", "loaded_vram_mb": 16000, "kv_budget_mb": 1024}, "resident": map[string]any{"engine": "vllm", "residency_source": "calibrated", "loaded_vram_mb": 20000, "sleeping_residual_mb": 1000}}
	f["lanes"] = []any{map[string]any{"lane_id": "main", "model": "resident", "gpu_devices": "0", "runtime_state": "loaded", "sleep_state": "awake", "sleep_mode_enabled": true, "effective_vram_mb": 20000, "lane_config": map[string]any{"model": "resident", "vllm": true}}}
	return f
}
func residentRegistry(t *testing.T, data map[string]any) (*Registry, *session, time.Time) {
	t.Helper()
	r := NewRegistry(time.Minute)
	now := time.Now()
	s := &session{Snapshot: Snapshot{Provider: 7, HasStatus: true, Heartbeat: now, Runtime: coldRuntime(t, data), Capabilities: []string{"org/model", "resident"}}, actions: map[string]bool{"sleep_lane": true, "delete_lane": true, "add_lane": true, "wake_lane": true}}
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	r.sessions[7] = s
	s.warm.observe(s.Runtime)
	s.residency.observe(s, now.Add(-time.Hour))
	r.warmQueue = map[string][]*warmWaiter{"org/model": {{ctx: t.Context(), arrived: now, providers: []int64{7}}}}
	return r, s, now
}
func TestReclaimRequiresFeasiblePostActionState(t *testing.T) {
	for _, tt := range []struct {
		name, expected string
		change         func(map[string]any)
	}{
		{"sleep", "sleep_lane", func(m map[string]any) {}}, {"host constrained", "delete_lane", func(m map[string]any) {
			m["host_memory"] = map[string]any{"source": "proc-meminfo", "available_mb": 6000}
		}},
		{"no sleep", "delete_lane", func(m map[string]any) { m["lanes"].([]any)[0].(map[string]any)["sleep_mode_enabled"] = false }},
		{"another GPU", "", func(m map[string]any) { m["lanes"].([]any)[0].(map[string]any)["gpu_devices"] = "3" }},
		{"too small", "", func(m map[string]any) { m["lanes"].([]any)[0].(map[string]any)["effective_vram_mb"] = 100 }},
		{"busy simple", "", func(m map[string]any) {
			m["lanes"].([]any)[0].(map[string]any)["backend_metrics"] = map[string]int{"requests_running": 1}
		}},
		{"retained static", "", func(m map[string]any) {
			l := m["lanes"].([]any)[0].(map[string]any)
			l["sleep_mode_enabled"] = false
			l["is_static"] = true
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := residentFixture()
			tt.change(m)
			r, s, now := residentRegistry(t, m)
			a := r.reclaim(s, "org/model", now, false)
			if tt.expected == "" {
				if a != nil {
					t.Fatal(a)
				}
				return
			}
			if a == nil || a.command != tt.expected || a.lane != "main" {
				t.Fatal(a)
			}
			if ready, ok := r.ReadinessFor(7, "org/model"); !ok || ready.Tier != "cold_reclaim" {
				t.Fatal(ready, ok)
			}
			s.residency.ages["main"].loaded = now
			if a = r.reclaim(s, "org/model", now, false); a != nil {
				t.Fatal("ignored residency tenure", a)
			}
		})
	}
}
func TestDrainPolicyProtectsQueuesAndExistingBookings(t *testing.T) {
	r, s, now := residentRegistry(t, residentFixture())
	s.warm.active["main"] = 1
	r.demand = map[string]*modelDemand{"org/model": {score: 4, updated: now}}
	r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	r.planner.mode = "simple"
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("simple drained busy lane")
	}
	r.planner.mode = "lru"
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.command != "sleep_lane" {
		t.Fatal(a)
	}
	s.residency.action = a
	s.residency.draining = true
	if r.acquireWarmLocked([]int64{7}, "resident", 5, 0, nil) != nil {
		t.Fatal("granted new workload while draining")
	}
	// An unbooked waiter does not revoke a committed drain. Even one
	// remaining target still needs the capacity, unlike a fresh decision.
	r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	r.warmQueue["org/model"] = r.warmQueue["org/model"][:1]
	if !r.needResidency(s, a) || r.reclaim(s, "org/model", now, false) == nil {
		t.Fatal("an unbooked waiter revoked the committed drain")
	}
	// A tied backlog must prevent a new drain, even if it appeared
	// while the planner was checking the external admission guards.
	s.residency.draining = false
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("started a fresh drain for one target waiter")
	}
	r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	if r.needResidency(s, a) || r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("ignored victim waiter")
	}
	delete(r.warmQueue, "resident")
	r.warmQueue["org/model"] = r.warmQueue["org/model"][:1]
	r.planner.mode = "demand"
	r.demand = map[string]*modelDemand{"resident": {score: 3, updated: now}}
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("drained without sufficient target demand")
	}
}
func TestIdleTiersProtectLastLaneAndTrackActualActivity(t *testing.T) {
	f := residentFixture()
	r, s, now := residentRegistry(t, f)
	r.planner.idle = time.Minute
	if r.idleSleep(s, now) != nil {
		t.Fatal("last lane")
	}
	l := f["lanes"].([]any)[0].(map[string]any)
	other := map[string]any{"lane_id": "side", "model": "side", "runtime_state": "loaded", "sleep_state": "unsupported"}
	f["lanes"] = []any{l, other}
	s.Runtime = coldRuntime(t, f)
	s.residency.observe(s, now)
	if a := r.idleSleep(s, now); a == nil || a.lane != "main" || a.level != 1 {
		t.Fatal(a)
	}
	s.residency.recordUse("main", now)
	if r.idleSleep(s, now) != nil {
		t.Fatal("ignored recent traffic")
	}
	l["sleep_state"] = "sleeping"
	s.Runtime = coldRuntime(t, f)
	s.residency.observe(s, now)
	if a := r.idleSleep(s, now.Add(24*time.Hour)); a == nil || a.level != 2 {
		t.Fatal(a)
	}
}
func TestReplicasRequireMeasuredFreeCapacityAndLeaveEveryLaneIntact(t *testing.T) {
	f := residentFixture()
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "demand"
	r.demand = map[string]*modelDemand{"resident": {score: 3, updated: now}}
	delete(r.warmQueue, "org/model")
	if r.replicaPlan(s, "resident", now) != nil {
		t.Fatal("replica displaced an occupied GPU")
	}
	dev := f["devices"].(map[string]any)
	dev["devices"] = append(dev["devices"].([]any), map[string]any{"health": "ok", "memory_total_mb": 24000, "memory_free_mb": 24000, "extra": map[string]int{"index": 1}})
	dev["free_memory_mb"] = 27000
	f["gpu_devices"] = "all"
	s.Runtime = coldRuntime(t, f)
	s.residency.observe(s, now)
	p := r.replicaPlan(s, "resident", now)
	if p == nil || p.lane != "planner-resident-2" || p.params["gpu_devices"] != "1" {
		t.Fatal(p)
	}
	rows, ok := s.desiredLaneSet("", p.params)
	if !ok || len(rows) != 2 || rows[0].(map[string]any)["lane_id"] != "main" {
		t.Fatal(rows)
	}
	r.planner.mode = "simple"
	if r.replicaPlan(s, "resident", now) != nil {
		t.Fatal("simple speculated")
	}
	var original []coldLane
	_ = json.Unmarshal(s.Runtime["lanes"], &original)
	if len(original) != 1 || !slices.Contains(s.Capabilities, original[0].Model) {
		t.Fatal(original)
	}
}

func TestWarmRebookingDoesNotCountAsNewDemand(t *testing.T) {
	r := peerFixture(t, "demand")
	r.RecordDemand("m", false)
	lease, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 1)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	retry, err := lease.Recheck(t.Context(), "m", 1)
	if err != nil {
		t.Fatal(err)
	}
	retry.Release()
	if rows := r.DemandSnapshot(); len(rows) != 1 || rows[0].Count != 1 {
		t.Fatalf("capacity acquisition inflated demand: %+v", rows)
	}
}
