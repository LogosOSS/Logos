package worker

import (
	"os"
	"testing"
	"time"
)

// A standby in the same worker is an existing allocation. Replication controls
// adding a lane, independent of the lower demand needed to wake that standby.
func TestDemandWakeWithServingSibling(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		score                          float64
		replicate, serving, expectWake bool
	}{
		{"sleeping only", .7, false, false, true},
		{"replication disabled", .7, false, true, true},
		{"replication enabled", .7, true, true, true},
		{"low demand", .4, true, true, false},
		{"high demand", 3, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			standby := map[string]any{"lane_id": "standby", "model": "resident", "sleep_state": "sleeping", "runtime_state": "loaded", "gpu_devices": "1"}
			rows := []any{standby}
			if tc.serving {
				rows = append(rows, f["lanes"].([]any)[0])
			}
			f["lanes"] = rows
			r, s, now := residentRegistry(t, f)
			r.planner.mode = "demand"
			r.planner.replicate = tc.replicate
			r.demand = map[string]*modelDemand{"resident": {score: tc.score, updated: now}}
			if p := r.replicaPlan(s, "resident", now); p != nil {
				t.Fatalf("used capacity queued for another model: %+v", p)
			}
			r.warmQueue = nil
			p := r.replicaPlan(s, "resident", now)
			if (p != nil) != tc.expectWake || p != nil && (p.action != "wake_lane" || p.lane != "standby") {
				t.Fatalf("wake=%v, got %+v", tc.expectWake, p)
			}
			if p != nil {
				s.cold, s.extra = p, p
				if !r.stillWantsReplica(s, p) {
					t.Fatal("lost a valid wake before dispatch")
				}
				f["devices"].(map[string]any)["devices"].([]any)[1].(map[string]any)["memory_free_mb"] = 10
				s.statuses++
				simpleReport(t, s, f, now)
				if r.stillWantsReplica(s, p) {
					t.Fatal("wake admitted after the device filled up")
				}
			}
		})
	}
}

func TestSimpleReplicaBacksOffOnFailedSibling(t *testing.T) {
	for _, tc := range []struct {
		name, model, state string
		blocked            bool
	}{
		{"failed", "resident", "error", true},
		{"starting", "resident", "starting", true},
		{"unrelated failure", "other", "error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			rows := f["lanes"].([]any)
			f["lanes"] = append(rows, map[string]any{"lane_id": "replica", "model": tc.model, "runtime_state": tc.state, "gpu_devices": "0"})
			r, s, start := simpleRegistry(t, f)
			r.coldCooldown = map[coldKey]time.Time{{s.Provider, "resident"}: start.Add(-time.Hour)}
			observe := func(delta time.Duration) *coldProposal {
				now := start.Add(delta)
				simpleReport(t, s, f, now)
				return r.chooseSimpleReplica(now).plan
			}
			if observe(0) != nil {
				t.Fatal("unsupported first sample")
			}
			p := observe(10 * time.Second)
			if (p == nil) != tc.blocked {
				t.Errorf("blocked=%v, plan %+v", tc.blocked, p)
			}
			f["lanes"] = rows
			observe(11 * time.Second)
			if p = observe(21 * time.Second); p == nil || p.action != "add_lane" {
				t.Fatal("retained failure after lane left")
			}
		})
	}
}

func TestDemandAdditionalAndFirstLaneOnDifferentWorkers(t *testing.T) {
	empty := simpleFixture()
	empty["lanes"] = []any{}
	r, serving, free, now := queuedPeers(t, "demand", simpleFixture(), empty)
	r.planner.replicate = true
	r.demand = map[string]*modelDemand{"resident": {score: 2.5, updated: now}}
	extra := r.replicaPlan(serving, "resident", now)
	if extra == nil || extra.action != "add_lane" {
		t.Fatal("no additional plan on serving worker")
	}
	serving.cold = extra
	if p := r.replicaPlan(free, "resident", now); p != nil {
		t.Fatal("scheduled around a required first load")
	}
	serving.extra = extra
	first := r.replicaPlan(free, "resident", now)
	if first == nil || first.action != "add_lane" || first.lane != "planner-resident" {
		t.Fatalf("speculative replica suppressed first copy on another worker: %+v", first)
	}
	free.cold, free.extra = first, first
	if !r.stillWantsReplica(serving, extra) || !r.stillWantsReplica(free, first) {
		t.Fatal("independent reservations invalidated each other")
	}
	free.extra = nil
	if !r.stillWantsReplica(serving, extra) {
		t.Fatal("a queued first load invalidated the independent reservation")
	}
	free.extra = first
	_, third, _ := residentRegistry(t, empty)
	third.Provider = 9
	r.sessions[third.Provider] = third
	if r.replicaPlan(third, "resident", now) != nil {
		t.Fatal("duplicate first load")
	}
}
func TestDemandLoadsEachEligibleWorkerOnlyWithoutDedup(t *testing.T) {
	for _, tc := range []struct {
		dedup string
		want  bool
	}{{"", false}, {"true", false}, {" 0 ", true}, {"FALSE", true}, {"no", true}} {
		t.Run("dedup="+tc.dedup, func(t *testing.T) {
			t.Setenv("LOGOS_PLANNER_CROSS_PROVIDER_DEDUP", tc.dedup)
			r, a, b, now := queuedPeers(t, "demand", simpleFixture(), simpleFixture())
			r.planner.replicate = true
			r.demand = map[string]*modelDemand{"resident": {score: 2.5, updated: now}}
			_, c, _ := residentRegistry(t, residentFixture())
			c.Provider = 9
			r.sessions[9] = c
			a.cold = r.replicaPlan(a, "resident", now)
			if a.cold == nil || a.cold.lane != "planner-resident-2" {
				t.Fatal("missing initial replica")
			}
			a.extra = a.cold
			b.cold = r.replicaPlan(b, "resident", now)
			b.extra = b.cold
			if (b.cold != nil) != tc.want || b.cold != nil && b.cold.lane != "planner-resident-2" {
				t.Fatalf("second worker planned %+v", b.cold)
			}
			if !r.stillWantsReplica(a, a.cold) || b.cold != nil && !r.stillWantsReplica(b, b.cold) {
				t.Fatal("lost pending placement")
			}
			if p := r.replicaPlan(c, "resident", now); p != nil {
				t.Fatalf("third worker has no space for an extra lane: %+v", p)
			}
		})
	}
}

func TestUnavailableReplicaCannotWakeOrAllocate(t *testing.T) {
	for _, state := range []string{"error", "starting"} {
		for _, sleep := range []string{"awake", "sleeping"} {
			t.Run(state+"-"+sleep, func(t *testing.T) {
				f := simpleFixture()
				failed := map[string]any{"lane_id": "planner-resident", "model": "resident", "runtime_state": state, "sleep_state": sleep, "gpu_devices": "1"}
				f["lanes"] = []any{failed}
				r, s, now := residentRegistry(t, f)
				r.warmQueue = nil
				r.planner.mode = "demand"
				r.planner.replicate = true
				r.demand = map[string]*modelDemand{"resident": {score: 3, updated: now}}
				r.coldCooldown = map[coldKey]time.Time{{s.Provider, "resident"}: now.Add(-time.Hour)}
				if _, p := r.coldCandidateLocked("resident", []int64{s.Provider}, nil); p != nil {
					t.Errorf("broken lane selected on demand: %+v", p)
				}
				if p := r.replicaPlan(s, "resident", now); p != nil {
					t.Errorf("broken lane selected speculatively: %+v", p)
				}
				// A healthy sibling must not allow bypassing backoff via a fresh ID.
				f["lanes"] = append(f["lanes"].([]any), simpleFixture()["lanes"].([]any)[0])
				s.statuses++
				simpleReport(t, s, f, now)
				if p := r.replicaPlan(s, "resident", now); p != nil {
					t.Errorf("broken sibling bypassed: %+v", p)
				}
			})
		}
	}
}
func TestDemandAdmissionOnlyAddsAfterSustainedInterest(t *testing.T) {
	for _, tc := range []struct {
		name               string
		present, replicate bool
		score              float64
		want               string
	}{
		{"first lane", false, false, 1.2, "planner-resident"},
		{"below first load floor", false, false, .7, ""},
		{"replication disabled", true, false, 2.5, ""},
		{"short burst", true, true, 1.2, ""},
		{"sustained interest", true, true, 2.5, "planner-resident-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			if !tc.present {
				f["lanes"] = []any{}
			}
			r, s, now := residentRegistry(t, f)
			r.warmQueue = nil
			r.planner.mode = "demand"
			r.planner.replicate = tc.replicate
			r.demand = map[string]*modelDemand{"resident": {score: tc.score, updated: now}}
			p := r.replicaPlan(s, "resident", now)
			if (p == nil) != (tc.want == "") || p != nil && (p.lane != tc.want || p.action != "add_lane") {
				t.Errorf("expected %q, got %+v", tc.want, p)
			}
			r.coldCooldown = map[coldKey]time.Time{{s.Provider, "resident"}: now.Add(time.Hour)}
			if r.replicaPlan(s, "resident", now) != nil {
				t.Fatal("bypassed active cooldown")
			}
		})
	}
}

func TestPendingReplicaDoesNotMakeLastCopyExpendable(t *testing.T) {
	empty := simpleFixture()
	empty["lanes"] = []any{}
	r, a, b, now := queuedPeers(t, "demand", simpleFixture(), empty)
	r.demand = map[string]*modelDemand{"resident": {score: 3, updated: now}}
	r.planner.replicate = true
	p := r.replicaPlan(b, "resident", now)
	if p == nil {
		t.Fatal("no replica plan")
	}
	b.cold, b.extra = p, p
	candidates := []victim{{lane: a.residency.rows[0]}}
	if len(r.spareCopies(candidates)) != 0 {
		t.Fatal("counted an unconfirmed plan")
	}
	row := map[string]any{"lane_id": p.lane, "model": p.model, "gpu_devices": "1"}
	empty["lanes"] = []any{row}
	for _, state := range []string{"starting", "error", "running"} {
		row["runtime_state"] = state
		if err := r.receive(b, Frame{Type: "status", Runtime: coldRuntime(t, empty)}); err != nil {
			t.Fatal(err)
		}
		if got := len(r.spareCopies(candidates)); (got == 1) != (state == "running") {
			t.Errorf("%s: %d spare copies", state, got)
		}
	}
}
func TestReplicaSelectionSkipsUnavailablePeer(t *testing.T) {
	for _, tc := range []struct {
		state, sleep, tier string
	}{
		{"absent", "", "cold"},
		{"error", "awake", ""},
		{"loaded", "sleeping", "sleeping"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			f := simpleFixture()
			f["lanes"] = []any{}
			if tc.state != "absent" {
				f["lanes"] = []any{map[string]any{"model": "resident", "lane_id": "planner-resident", "runtime_state": tc.state, "sleep_state": tc.sleep, "gpu_devices": "1"}}
			}
			r, a, b, now := queuedPeers(t, "demand", simpleFixture(), f)
			r.planner.replicate = true
			r.demand = map[string]*modelDemand{"resident": {score: 3, updated: now}}
			ready, ok := r.ReadinessFor(b.Provider, "resident")
			if ok != (tc.tier != "") || ready.Tier != tc.tier {
				t.Errorf("ranked %s as %+v, eligible=%v", tc.state, ready, ok)
			}
			p := r.replicaPlan(b, "resident", now)
			if (p != nil) != (tc.state == "absent") {
				t.Errorf("unexpected remote replica under low pressure: %+v", p)
			}
			if tc.state == "loaded" {
				r.warmQueue = map[string][]*warmWaiter{"resident": {{ctx: t.Context(), providers: []int64{a.Provider, b.Provider}}}}
				if p := r.replicaPlan(b, "resident", now); p == nil || p.action != "wake_lane" {
					t.Errorf("no remote wake under pressure: %+v", p)
				}
			}
		})
	}
}

func TestAutomaticReplicaSwitch(t *testing.T) {
	const env = "LOGOS_REPLICATE_ON_FREE_VRAM"
	t.Setenv(env, "")
	if err := os.Unsetenv(env); err != nil {
		t.Fatal(err)
	}
	if !newResidencyPolicy().replicate {
		t.Fatal("disabled by default")
	}
	for _, raw := range []string{"true", "True", "1", "yes", "YES", " TRUE "} {
		t.Setenv(env, raw)
		if !newResidencyPolicy().replicate {
			t.Errorf("replication disabled by %q", raw)
		}
	}
	for _, raw := range []string{"false", "False", "0", "no", "NO", "  false  "} {
		t.Setenv(env, raw)
		if newResidencyPolicy().replicate {
			t.Errorf("replication enabled by %q", raw)
		}
	}
}
