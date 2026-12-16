package worker

import (
	"context"
	"math"
	"testing"
	"time"
)

func simpleFixture() map[string]any {
	f := residentFixture()
	f["gpu_devices"] = "all"
	dev := f["devices"].(map[string]any)
	dev["devices"] = append(dev["devices"].([]any), map[string]any{"health": "ok", "memory_total_mb": 24000, "memory_free_mb": 24000, "extra": map[string]int{"index": 1}})
	dev["free_memory_mb"] = 27000
	f["lanes"].([]any)[0].(map[string]any)["backend_metrics"] = map[string]any{"requests_running": 2, "queue_waiting": 1}
	f["model_profiles"].(map[string]any)["resident"].(map[string]any)["cold_load_time_s"] = 8
	return f
}

func simpleRegistry(t *testing.T, f map[string]any) (*Registry, *session, time.Time) {
	t.Helper()
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "simple"
	r.planner.replicate = true
	r.coldDisabled = false
	delete(r.warmQueue, "org/model")
	return r, s, now.Add(-10 * time.Second)
}
func simpleReport(t *testing.T, s *session, f map[string]any, now time.Time) {
	t.Helper()
	f["timestamp"] = now
	s.Runtime = coldRuntime(t, f)
	s.warm.observe(s.Runtime)
	s.residency.observe(s, now)
}
func TestSimpleReplicaUsesFreshIntervalsAndRechecksAdmission(t *testing.T) {
	f := simpleFixture()
	r, s, start := simpleRegistry(t, f)
	observe := func(seconds int) replicaOption {
		now := start.Add(time.Duration(seconds) * time.Second)
		simpleReport(t, s, f, now)
		return r.chooseSimpleReplica(now)
	}
	if observe(0).plan != nil || observe(7).plan != nil || r.chooseSimpleReplica(start.Add(9*time.Second)).plan != nil {
		t.Fatal("counted an incomplete or repeated interval")
	}
	choice := observe(8)
	p := choice.plan
	if p == nil || p.action != "add_lane" || p.params["gpu_devices"] != "1" || p.lane != "planner-resident-2" || choice.target != s {
		t.Fatalf("expected a separate GPU, got %+v", p)
	}
	s.cold, s.extra, s.extraWindow = p, p, r.pressure[p.model]
	if !r.stillNeedsCold(s, p) {
		t.Fatal("lost valid proposal")
	}
	if observe(9).plan != nil {
		t.Fatal("planned a concurrent replica")
	}
	s.lockUpdates = map[string]lockRevision{"*": {held: true}}
	if r.stillNeedsCold(s, p) {
		t.Fatal("ignored new worker lock")
	}
	clear(s.lockUpdates)
	s.ID = "reconnected"
	if r.stillNeedsCold(s, p) {
		t.Fatal("reused old connection measurements")
	}
	s.ID = ""
	f["lanes"].([]any)[0].(map[string]any)["backend_metrics"].(map[string]any)["queue_waiting"] = 0
	simpleReport(t, s, f, start.Add(10*time.Second))
	if r.stillNeedsCold(s, p) {
		t.Fatal("pressure cleared before dispatch")
	}
}

func TestSimpleReplicaNeedsContinuousPressure(t *testing.T) {
	for _, test := range []string{"stale", "cleared", "missing", "new session", "gap", "invalid gauge"} {
		t.Run(test, func(t *testing.T) {
			f := simpleFixture()
			r, s, start := simpleRegistry(t, f)
			metrics := f["lanes"].([]any)[0].(map[string]any)["backend_metrics"].(map[string]any)
			simpleReport(t, s, f, start)
			r.chooseSimpleReplica(start)
			now := start.Add(5 * time.Second)
			switch test {
			case "stale":
				now = start.Add(time.Minute)
			case "cleared":
				metrics["queue_waiting"] = 0
			case "missing":
				delete(metrics, "requests_running")
			case "new session":
				s.ID = "new"
			case "gap":
				now = start.Add(time.Minute)
			case "invalid gauge":
				metrics["requests_running"] = "+Inf"
			}
			if test != "stale" {
				simpleReport(t, s, f, now)
			}
			if r.chooseSimpleReplica(now).plan != nil {
				t.Fatal("discontinuous report triggered a load")
			}
			metrics["queue_waiting"], metrics["requests_running"] = 1, 2
			now = now.Add(4 * time.Second)
			simpleReport(t, s, f, now)
			if r.chooseSimpleReplica(now).plan != nil {
				t.Fatal("credited pressure before reset")
			}
			now = now.Add(8 * time.Second)
			simpleReport(t, s, f, now)
			if r.chooseSimpleReplica(now).plan == nil {
				t.Fatal("did not recover")
			}
		})
	}
}
func TestSimpleReplicaPlacement(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"standby", "wake_lane"}, {"busy card standby", "add_lane"}, {"operator restore", ""}, {"other model", ""}, {"startup", ""}, {"busy card", ""}, {"unknown device", ""}, {"first lane", ""}, {"disabled", ""}, {"cooldown", ""}, {"guard", ""}, {"locked", ""}, {"no telemetry", ""}, {"lane limit", ""}, {"no profile", ""}, {"unsupported", ""}, {"retry", ""}, {"unavailable", ""}, {"short context", ""}, {"restore pending", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			r, s, now := simpleRegistry(t, f)
			lanes := f["lanes"].([]any)
			standby := map[string]any{"lane_id": "parked", "model": "resident", "sleep_state": "sleeping", "runtime_state": "loaded", "gpu_devices": "1"}
			switch tc.name {
			case "standby", "busy card standby", "operator restore", "retry":
				if tc.name == "busy card standby" {
					standby["gpu_devices"] = "0"
				}
				if tc.name == "operator restore" {
					standby["model"] = "other"
					s.lockUpdates = map[string]lockRevision{"parked": {held: true}}
				}
				if tc.name == "retry" {
					s.residency.retry = map[string]time.Time{"parked": now.Add(time.Hour)}
					f["max_lanes"] = 2
				}
				f["lanes"] = append(lanes, standby)
			case "other model", "startup":
				standby["model"], standby["sleep_state"] = "other", "awake"
				if tc.name == "startup" {
					standby["runtime_state"] = "starting"
				}
				f["lanes"] = append(lanes, standby)
			case "busy card":
				lanes[0].(map[string]any)["gpu_devices"] = "1"
			case "unknown device":
				lanes[0].(map[string]any)["gpu_devices"] = "all"
			case "first lane":
				r.warmQueue["org/model"] = []*warmWaiter{{ctx: t.Context(), providers: []int64{7}}}
			case "disabled":
				r.planner.replicate = false
			case "cooldown":
				r.coldCooldown = map[coldKey]time.Time{{7, "resident"}: now.Add(time.Hour)}
			case "guard":
				r.coldDisabled = true
			case "locked":
				s.lockUpdates = map[string]lockRevision{"planner-resident-2": {held: true}}
			case "no telemetry":
				f["devices"].(map[string]any)["telemetry_available"] = false
			case "lane limit":
				f["max_lanes"] = 1
			case "no profile":
				delete(f, "model_profiles")
			case "unsupported":
				s.actions["add_lane"] = false
			case "unavailable":
				f["devices"].(map[string]any)["devices"].([]any)[1].(map[string]any)["health"] = "error"
			case "short context":
				f["model_profiles"].(map[string]any)["resident"].(map[string]any)["max_context_length"] = 512
				r.warmQueue["resident"] = []*warmWaiter{{ctx: t.Context(), providers: []int64{7}, tokens: 8192}}
			case "restore pending":
				s.residency.action = &residencyAction{model: "other"}
			}
			simpleReport(t, s, f, now)
			r.chooseSimpleReplica(now)
			now = now.Add(10 * time.Second)
			simpleReport(t, s, f, now)
			p := r.chooseSimpleReplica(now).plan
			if tc.want == "" && p != nil || tc.want != "" && (p == nil || p.action != tc.want) {
				t.Fatalf("want %q got %+v", tc.want, p)
			}
		})
	}
}

func TestSimpleReplicaUsesAuthorizedContextAndLearnedTime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		providers []int64
		window    int
		want      int64
	}{
		{"fast peer", []int64{7, 8}, 65536, 8}, {"pinned", []int64{7}, 65536, 7}, {"short peer", []int64{7, 8}, 512, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			metrics := f["lanes"].([]any)[0].(map[string]any)["backend_metrics"].(map[string]any)
			metrics["queue_waiting"] = 0
			r, s, now := simpleRegistry(t, f)
			g := simpleFixture()
			g["lanes"] = []any{}
			g["model_profiles"].(map[string]any)["resident"].(map[string]any)["max_context_length"] = tc.window
			_, peer, _ := simpleRegistry(t, g)
			peer.Provider = 8
			r.sessions[8] = peer
			r.latency = map[latencyKey]latencyValue{{"resident", 8, "cold"}: {seconds: 4, count: 1}}
			lease := r.acquireWarmLocked(tc.providers, "resident", 8000, 0, nil)
			if lease == nil {
				t.Fatal("missing warm lease")
			}
			defer lease.Release()
			metrics["queue_waiting"] = 1
			for _, ts := range []time.Time{now, now.Add(8 * time.Second)} {
				simpleReport(t, s, f, ts)
				simpleReport(t, peer, g, ts)
				best := r.chooseSimpleReplica(ts)
				if ts == now {
					continue
				}
				if best.target == nil || best.target.Provider != tc.want {
					t.Fatalf("expected provider %d, got %+v", tc.want, best.plan)
				}
			}
			lease.Release()
			if len(s.warm.bookings) != 0 {
				t.Fatal("retained released booking")
			}
		})
	}
}
func TestSimpleReplicaSignal(t *testing.T) {
	now := time.Now()
	hist := func(n int) telemetry { return telemetry{"0.01": 1000, "0.05": 1000 + n, "+Inf": 1000 + n} }
	for _, tc := range []struct{ running, headroom, want float64 }{{2, 0, 10}, {2, 2, 5}, {1, 0, 0}} {
		var w pressureWindow
		lane := engineLoad{key: engineKey{provider: 7}, running: tc.running, busy: tc.running, headroom: tc.headroom}
		for i, second := range []int{0, 1, 13} {
			lane.histogram = hist(i)
			lane.stamp = now.Add(time.Duration(second) * time.Second)
			measured := w.observe([]engineLoad{lane}, nil)[7].seconds
			if i == 2 && math.Abs(measured-tc.want) > .01 {
				t.Fatalf("got %v want %v", measured, tc.want)
			}
		}
	}
	if slowdown(hist(10), hist(0)) != 0 || slowdown(hist(1), hist(1)) != 0 || slowdown(hist(1), telemetry{"0.02": 1, "0.05": 2, "+Inf": 2}) != 0 {
		t.Fatal("invalid or unchanged histogram")
	}
	var w pressureWindow
	queued := engineLoad{key: engineKey{provider: 7}, waiting: 2, bookings: []replicaWork{{[]int64{7, 8}, 2000}}}
	clear := engineLoad{key: engineKey{provider: 8}, window: 4000}
	if len(w.rates([]engineLoad{queued, clear}, nil)) != 0 {
		t.Fatal("ignored compatible peer")
	}
	clear.window = 1000
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	queue := []*warmWaiter{{ctx: t.Context(), providers: []int64{7, 8, 7}, tokens: 6000}, {ctx: ctx, providers: []int64{7}}}
	rates := w.rates([]engineLoad{queued, clear}, queue)
	if rates[7].rate != 3 || rates[8].rate != 3 || rates[7].tokens != 6000 {
		t.Fatal(rates)
	}
}
