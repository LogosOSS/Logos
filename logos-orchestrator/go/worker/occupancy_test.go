package worker

import "testing"

func TestUnknownLaunchOverrideCannotProveDisjointPlacement(t *testing.T) {
	a := coldLane{Effective: "0", GPUs: "0"}
	b := coldLane{Effective: "1", GPUs: "1"}
	if !disjointGPUs(a, b) {
		t.Fatal("lost placement from earlier workers")
	}
	d := coldDevice{Free: 20000, Total: 24000}
	s := coldDevices{Devices: []coldDevice{d}, Free: 20000}
	for _, env := range []map[string]any{
		{"CUDA_VISIBLE_DEVICES": "GPU-example"},
		{"CUDA_VISIBLE_DEVICES": ""},
		{"CUDA_VISIBLE_DEVICES": "all"},
		{"CUDA_DEVICE_ORDER": "FASTEST_FIRST"},
	} {
		a.Config = map[string]any{"vllm_config": map[string]any{"env_overrides": env}}
		if disjointGPUs(a, b) || s.canWake(&a, coldProfile{TP: 1}, 16000) {
			t.Errorf("used pre-override placement for %v", env)
		}
	}
	a.Config = map[string]any{"vllm_config": map[string]any{"env_overrides": map[string]any{"CUDA_VISIBLE_DEVICES": "1"}}}
	a.Occupied = "1"
	if disjointGPUs(a, b) {
		t.Error("ignored observed GPU overlap")
	}
	a.Occupied = "0"
	if !disjointGPUs(a, b) || !s.canWake(&a, coldProfile{TP: 1}, 16000) {
		t.Error("ignored measured allocation")
	}
}
