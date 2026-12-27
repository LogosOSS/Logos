package worker

import (
	"strconv"
	"strings"
	"testing"
)

func TestLoadIDIncludesEveryResidentHandle(t *testing.T) {
	const model = "org:sub model/x"
	const base = "planner-org_sub_model_x"
	row := func(id, owner, state string) map[string]any {
		return map[string]any{"lane_id": id, "model": owner, "runtime_state": state, "gpu_devices": "0"}
	}
	primary := row(base, model, "running")
	second := row(base+"-2", model, "loaded")
	other := row(base+"-2", model+"-2", "loaded")
	many := []any{primary}
	for i := 2; i <= 15; i++ {
		many = append(many, row(base+"-"+strconv.Itoa(i), model, "loaded"))
	}
	for _, tc := range []struct {
		name       string
		rows       []any
		suffix     string
		manualOnly bool
	}{
		{"first", []any{}, "", false},
		{"second", []any{primary}, "-2", false},
		{"third", []any{primary, second}, "-3", false},
		{"sixteenth", many, "-16", false},
		{"reuse second", []any{primary, row(base+"-3", model, "loaded")}, "-2", false},
		{"reuse first", []any{second}, "", false},
		{"unrelated suffix", []any{other}, "", false},
		{"other model", []any{primary, other}, "-3", false},
		{"alias", []any{row(base, "org/sub_model_x", "loaded")}, "-2", false},
		{"failed handle", []any{row(base, model, "error")}, "-2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			f["max_lanes"] = 20
			f["lanes"] = tc.rows
			profiles := f["model_profiles"].(map[string]any)
			profiles[model] = profiles["resident"]
			_, s, _ := residentRegistry(t, f)
			s.Capabilities = append(s.Capabilities, model)
			check := func(path string, p *coldProposal) {
				t.Helper()
				if p == nil || p.action != "add_lane" || p.lane != base+tc.suffix || p.params["lane_id"] != p.lane || p.params["model"] != model {
					t.Errorf("%s: expected %q, got %+v", path, base+tc.suffix, p)
				}
			}
			check("manual", manualPlan(s, model, 0))
			if !tc.manualOnly {
				check("demand", planPlacement(s, model, true))
				check("simple", placementFor(s, model).replicaLoad(s, model, 0))
			}
		})
	}
}

func TestContendedManualAndPlannedIDs(t *testing.T) {
	const model = "resident-2"
	f := simpleFixture()
	profiles := f["model_profiles"].(map[string]any)
	profiles[model] = profiles["resident"]
	f["lanes"].([]any)[0].(map[string]any)["lane_id"] = "planner-resident"
	r, s, _ := residentRegistry(t, f)
	s.Capabilities = append(s.Capabilities, model)
	first, other := manualPlan(s, "resident", 0), s.coldPlan(model)
	if first == nil || other == nil || first.lane != other.lane || first.lane != "planner-resident-2" {
		t.Fatalf("no overlapping candidates: %+v %+v", first, other)
	}
	s.cold = first
	if _, p := r.coldCandidateLocked(model, []int64{s.Provider}, nil); p != nil {
		t.Fatal("double reservation")
	}
	call := operatorRequest(t.Context(), Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	response := call("lanes/add", `{"provider_id":7,"lane":{"model":"resident"}}`)
	if response.Code != 409 || !strings.Contains(response.Body.String(), "already in flight") {
		t.Fatalf("duplicate click: %d %v", response.Code, response.Body)
	}
	f["lanes"] = append(f["lanes"].([]any), map[string]any{"lane_id": first.lane, "model": "resident", "runtime_state": "loaded", "gpu_devices": "0"})
	if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
		t.Fatal(err)
	}
	s.cold = nil
	if s.recheckLoad(other, s.coldPlan(model)) || s.recheckLoad(first, manualPlan(s, "resident", 0)) {
		t.Fatal("stale placement survived a new snapshot")
	}
	_, p := r.coldCandidateLocked(model, []int64{s.Provider}, nil)
	for _, plan := range []*coldProposal{p, manualPlan(s, model, 0), planPlacement(s, model, true)} {
		if plan == nil || plan.lane != "planner-resident-2-2" || plan.params["lane_id"] != plan.lane {
			t.Errorf("wrong collision resolution: %+v", plan)
		}
	}
}

func TestManualLoadCapacityAndRankBudget(t *testing.T) {
	const model = "org/model"
	f := coldFixture()
	profile := f["model_profiles"].(map[string]any)[model].(map[string]any)
	profile["base_residency_mb"] = 24576
	profile["loaded_vram_mb"] = 24576
	profile["kv_budget_mb"] = 4096
	profile["kv_cache_to_max_model_len_pairs"] = []any{map[string]int{"kv_mb": 8192, "max_model_len": 131072}}
	f["startup_gmu_by_model"].(map[string]any)[model].(map[string]any)["gpu_memory_utilization"] = .5
	devices := f["devices"].(map[string]any)
	// 8 GiB weights and 8 GiB KV plus 1 GiB headroom on each rank.
	gpu := devices["devices"].([]any)[1].(map[string]any)
	gpu["memory_free_mb"] = 17408
	r, s, _ := residentRegistry(t, f)
	p := manualPlan(s, model, 8192)
	if p == nil || p.params["gpu_devices"] != "1,2" {
		t.Fatalf("expected a two-rank load: %+v", p)
	}
	config := p.params["vllm_config"].(map[string]any)
	if config["kv_cache_memory_bytes"] != "8G" || config["max_model_len"] != 131072 || config["tensor_parallel_size"] != 2 {
		t.Fatal(config)
	}
	gpu["memory_free_mb"] = 17407
	s.Runtime = coldRuntime(t, f)
	if manualPlan(s, model, 8192) != nil {
		t.Fatal("allocated more KV than available on one rank")
	}
	delete(f, "devices")
	s.Runtime = coldRuntime(t, f)
	if reason := r.manualRejection(s, model); !strings.Contains(reason, "No capacity information") || manualPlan(s, model, 8192) != nil {
		t.Fatalf("missing capacity: %q", reason)
	}
}
