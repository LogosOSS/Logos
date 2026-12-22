package worker

import (
	"maps"
	"testing"
)

func TestEngineAndWorkerQueueEstimates(t *testing.T) {
	for _, tc := range []struct {
		name                                             string
		active, running, waiting, booked, depth, service int
		want                                             float64
		warmth                                           int
	}{
		{"idle", 0, 0, 0, 0, 0, 0, 0, 0},
		{"free slot", 2, 2, 0, 0, 0, 3, 0, 1},
		{"scheduler and engine backlog", 1, 1, 3, 0, 2, 4, 5, 6},
		{"engine backlog", 8, 8, 40, 0, 0, 3, 33, 41},
		{"accepted includes waiters", 10, 4, 6, 0, 0, 20, 30, 7},
		{"accepted and booked include waiters", 10, 4, 6, 10, 0, 20, 30, 7},
		{"engine ahead", 0, 4, 6, 0, 0, 20, 30, 7},
		{"worker ahead", 10, 4, 0, 0, 0, 20, 30, 1},
		{"ledger ahead", 0, 0, 0, 10, 0, 20, 30, 1},
		{"one booked", 1, 0, 0, 0, 0, 20, 0, 1},
		{"three booked", 3, 0, 0, 0, 0, 20, 0, 1},
		{"full", 4, 0, 0, 0, 0, 20, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := residentFixture()
			l := f["lanes"].([]any)[0].(map[string]any)
			l["num_parallel"], l["active_requests"] = 4, tc.active
			l["backend_metrics"] = map[string]int{"requests_running": tc.running, "queue_waiting": tc.waiting, "e2e_latency_p50_seconds": tc.service}
			r, s, _ := residentRegistry(t, f)
			s.warm.active["main"] = tc.booked
			state, ok := r.estimateWithDepth(7, "resident", 0, tc.depth)
			if !ok || state.Tier != "warm" || state.Queue != tc.want || state.Seconds != tc.want || state.Warmth != tc.warmth {
				t.Fatalf("got %+v, want queue %g and warmth %d", state, tc.want, tc.warmth)
			}
		})
	}
}

func TestReclaimIncludesRemainingBatches(t *testing.T) {
	for _, tc := range []struct {
		name                                                string
		active, running, waiting, booked, parallel, service int
		want                                                float64
	}{
		{"idle", 0, 0, 0, 0, 4, 5, 3},
		{"empty service history", 1, 1, 2, 0, 1, 0, 12},
		{"four rounds", 1, 1, 3, 0, 1, 5, 23},
		{"partial round", 1, 1, 0, 0, 4, 5, 8},
		{"engine ahead", 0, 3, 1, 0, 2, 20, 43},
		{"worker ahead", 5, 0, 0, 0, 2, 20, 63},
		{"ledger ahead", 0, 0, 0, 5, 2, 20, 63},
		{"engine waiters counted once", 10, 4, 6, 10, 4, 5, 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := residentFixture()
			l := f["lanes"].([]any)[0].(map[string]any)
			l["num_parallel"], l["active_requests"] = tc.parallel, tc.active
			l["backend_metrics"] = map[string]int{"requests_running": tc.running, "queue_waiting": tc.waiting, "e2e_latency_p50_seconds": tc.service}
			r, s, _ := residentRegistry(t, f)
			s.warm.active["main"] = tc.booked
			state, ok := r.estimateWithDepth(7, "org/model", 0, 0)
			if !ok || state.Tier != "cold_reclaim" || state.Reclaim != tc.want || state.Seconds != 45+tc.want || state.Warmth != -1 {
				t.Fatalf("got %+v, want reclaim %g", state, tc.want)
			}
			r.latency = map[latencyKey]latencyValue{{"org/model", 7, "cold_reclaim"}: {seconds: 31, count: 1}}
			learned, ok := r.estimateWithDepth(7, "org/model", 0, 0)
			if !ok || learned.Seconds != 31 || learned.Reclaim != 0 {
				t.Fatal("learned total counted twice", learned)
			}
		})
	}
}

func TestEstimatedReclaimCoversFeasiblePlacement(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		first, second, expected int
	}{
		{"both lanes", 8000, 8000, 6},
		{"one sufficient", 18000, 2000, 3},
		{"second alone", 2000, 18000, 3},
		{"not enough", 3000, 4000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := residentFixture()
			first := f["lanes"].([]any)[0].(map[string]any)
			first["effective_vram_mb"] = tc.first
			second := maps.Clone(first)
			second["lane_id"], second["effective_vram_mb"] = "second", tc.second
			f["lanes"] = []any{first, second}
			r, _, _ := residentRegistry(t, f)
			state, ok := r.estimateWithDepth(7, "org/model", 0, 0)
			if ok != (tc.expected > 0) || state.Reclaim != float64(tc.expected) {
				t.Fatalf("got %+v, want reclaim %d", state, tc.expected)
			}
		})
	}
}

func TestEstimateSkipsMoreExpensiveBusyLane(t *testing.T) {
	f := residentFixture()
	f["devices"].(map[string]any)["devices"].([]any)[0].(map[string]any)["memory_total_mb"] = 64000
	f["startup_gmu_by_model"] = map[string]any{"org/model": map[string]any{"gpu_memory_utilization": .25}}
	first := f["lanes"].([]any)[0].(map[string]any)
	first["active_requests"] = 4
	first["num_parallel"] = 1
	second := maps.Clone(first)
	second["lane_id"], second["active_requests"] = "second", 1
	f["lanes"] = []any{first, second}
	r, s, now := residentRegistry(t, f)
	s.residency.ages["main"].lastUse = now.Add(-1)
	state, ok := r.estimateWithDepth(7, "org/model", 0, 0)
	if !ok || state.Reclaim != 6 {
		t.Fatalf("got %+v, want one round and eviction", state)
	}
}

func TestColdWaitIncludesBacklogAndLearnedService(t *testing.T) {
	r, _, _ := residentRegistry(t, coldFixture())
	r.latency = map[latencyKey]latencyValue{{"org/model", 7, "e2e"}: {seconds: 4, count: 1}}
	state, ok := r.estimateWithDepth(7, "org/model", 0, 2)
	if !ok || state.Tier != "cold" || state.Warmth != -1 || state.Queue != 8 || state.Seconds != 53 {
		t.Fatal(state)
	}
	load := laneLoad{parallel: 4, waiting: 8}
	if queue := load.wait(0, 0); queue != 6 {
		t.Fatalf("cold queue %g", queue)
	}
	r, _, _ = residentRegistry(t, sleepingPeer())
	state, ok = r.estimateWithDepth(7, "org/model", 0, 0)
	if !ok || state.Tier != "sleeping" || state.Warmth != 0 || state.Seconds != 2.5 {
		t.Fatal(state)
	}
}

func TestEstimatedWakeUsesOnlyOverlappingDevices(t *testing.T) {
	f := residentFixture()
	f["gpu_devices"] = "0,1"
	devices := f["devices"].(map[string]any)
	gpu := maps.Clone(devices["devices"].([]any)[0].(map[string]any))
	gpu["extra"] = map[string]int{"index": 1}
	devices["devices"] = append(devices["devices"].([]any), gpu)
	devices["free_memory_mb"] = 6000
	first := f["lanes"].([]any)[0].(map[string]any)
	other := maps.Clone(first)
	other["lane_id"], other["gpu_devices"], other["active_requests"] = "other", "1", 2
	target := map[string]any{"lane_id": "target", "model": "org/model", "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": "1", "effective_vram_mb": 500}
	f["lanes"] = []any{first, other, target}
	r, _, _ := residentRegistry(t, f)
	got, ok := r.estimateWithDepth(7, "org/model", 0, 0)
	if !ok || got.Tier != "sleeping_reclaim" || got.Overhead != 2.5 || got.Reclaim != 9 || got.Seconds != 11.5 || got.Warmth != 0 {
		t.Fatal(got)
	}
}

func TestEstimateReclaimExcludesUnusableLanes(t *testing.T) {
	for _, state := range []string{"stopped", "error", "cold", "starting", "sleeping"} {
		t.Run(state, func(t *testing.T) {
			f := residentFixture()
			l := f["lanes"].([]any)[0].(map[string]any)
			l["runtime_state"] = state
			if state == "sleeping" {
				l["sleep_state"] = "sleeping"
			}
			r, _, _ := residentRegistry(t, f)
			got, ok := r.estimateWithDepth(7, "org/model", 0, 0)
			if ok != (state == "sleeping") || ok && got.Reclaim != 3 {
				t.Fatal(got, ok)
			}
		})
	}
}

func TestReclaimPrefersAnIdleSiblingAndProtectsTarget(t *testing.T) {
	f := residentFixture()
	first := f["lanes"].([]any)[0].(map[string]any)
	first["effective_vram_mb"] = 18000
	second := maps.Clone(first)
	second["lane_id"], second["effective_vram_mb"] = "busy", 2000
	second["active_requests"], second["num_parallel"] = 2, 2
	second["backend_metrics"] = map[string]int{"requests_running": 2, "queue_waiting": 10, "e2e_latency_p50_seconds": 5}
	f["lanes"] = []any{second, first}
	r, s, now := residentRegistry(t, f)
	state, ok := r.estimateWithDepth(7, "org/model", 0, 0)
	if !ok || state.Tier != "cold_reclaim" || state.Reclaim != 3 || state.Queue != 0 || state.Overhead != 45 || state.Seconds != 48 {
		t.Fatalf("idle lane alone should suffice: %+v", state)
	}
	if got := r.evictionCandidates(s, "resident", now, true); len(got) != 0 {
		t.Fatal("selected a copy of the target as a victim")
	}
}

func TestReclaimCostFloorDoesNotGrantMissingCapacity(t *testing.T) {
	if got := estimateReclaimCost(nil); got != 3 {
		t.Fatalf("cost with no visible siblings = %g, want one idle unload", got)
	}
	steps := []reclaimStep{
		{action: residencyAction{reclaimSeconds: 3}},
		{action: residencyAction{reclaimSeconds: 8}},
	}
	if got := estimateReclaimCost(steps); got != 11 {
		t.Fatalf("sequential reclaim cost = %g, want 11", got)
	}

	f := residentFixture()
	f["lanes"] = []any{}
	r, s, now := residentRegistry(t, f)
	if _, ok := r.ReadinessFor(s.Provider, "org/model"); ok {
		t.Fatal("reported capacity without enough free memory or a lane to evict")
	}
	if s.coldPlan("org/model") != nil || r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("scheduled work with no way to reclaim memory")
	}

	devices := f["devices"].(map[string]any)
	devices["free_memory_mb"] = 24000
	devices["devices"].([]any)[0].(map[string]any)["memory_free_mb"] = 24000
	if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
		t.Fatal(err)
	}
	if state, ok := r.ReadinessFor(s.Provider, "org/model"); !ok || state.Tier != "cold" || state.Reclaim != 0 {
		t.Fatalf("a cold load with sufficient memory needs no reclaim, got %+v, available=%v", state, ok)
	}
}
