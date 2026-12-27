package worker

import (
	"context"
	"testing"
	"time"
)

func setContextFloor(f map[string]any) {
	profile := f["model_profiles"].(map[string]any)["org/model"].(map[string]any)
	profile["max_context_length"] = 262144
	profile["min_context_fraction"] = 1.0
	profile["kv_cache_to_max_model_len_pairs"] = []map[string]int{
		{"kv_mb": 1024, "max_model_len": 33000, "parallelity": 4},
		{"kv_mb": 2048, "max_model_len": 66000, "parallelity": 3},
		{"kv_mb": 8192, "max_model_len": 262144, "parallelity": 2},
	}
}

func contextFloorFixture(free int) map[string]any {
	f := coldFixture()
	setContextFloor(f)
	// 15,500 MiB per rank includes 1,024 MiB of KV. After the launch
	// margin, 19,500 MiB free leaves 4,000 MiB for a measured KV point.
	devices := f["devices"].(map[string]any)
	devices["devices"].([]any)[1].(map[string]any)["memory_free_mb"] = free
	devices["free_memory_mb"] = free + 34000
	return f
}

func TestQueuedLoadUsesWidestFittingContext(t *testing.T) {
	const model = "org/model"
	r, s, _ := residentRegistry(t, contextFloorFixture(19500))
	providers := []int64{s.Provider}
	if s.coldPlan(model) != nil || planPlacement(s, model, true) != nil {
		t.Fatal("speculative placement ignored the floor")
	}
	if e, ok := r.ReadinessFor(s.Provider, model); !ok || e.Tier != "cold" {
		t.Errorf("expected a direct cold start, got %+v, %v", e, ok)
	}
	chosen, p := r.coldCandidateLocked(model, providers, nil)
	if chosen != s || p == nil {
		t.Fatal("no placement for queued request")
	}
	kv := p.params["vllm_config"].(map[string]any)
	if kv["max_model_len"] != 66000 || kv["kv_cache_memory_bytes"] != "2G" {
		t.Fatal(kv)
	}
	if _, again := r.coldCandidateLocked(model, providers, nil); again != p || s.coldPlan(model) != nil {
		t.Fatal("request and speculative paths disagree with cached placement")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.warmQueue[model][0].ctx = ctx
	s.cold = p
	if !r.stillNeedsCold(s, p) {
		t.Fatal("valid placement rejected at dispatch")
	}
	cancel()
	r.warmQueue = nil
	r.hints = map[string]warmHint{model: {providers: providers, until: time.Now().Add(time.Minute)}}
	if r.stillNeedsCold(s, p) {
		t.Fatal("warmup kept canceled fallback alive")
	}
	s.cold = nil
	if _, p := r.coldCandidateLocked(model, providers, nil); p != nil {
		t.Fatal("warmup alone bypassed floor")
	}
}

func TestQueuedContextFloorRespectsPinsAndPrefersFullWindow(t *testing.T) {
	const model = "org/model"
	narrow := contextFloorFixture(19500)
	r, a, b, _ := queuedPeers(t, "demand", narrow, contextFloorFixture(24000))
	providers := []int64{a.Provider, b.Provider}
	r.enqueueWarm(model, &warmWaiter{ctx: t.Context(), providers: providers})
	if chosen, _ := r.coldCandidateLocked(model, providers, nil); chosen != b {
		t.Fatal("narrow lane preferred over a full window")
	}
	for key, value := range map[string]any{"kv_cache_memory_bytes": "2G", "max_model_len": 262144} {
		narrow["configured_vllm_by_model"] = map[string]any{model: map[string]any{key: value}}
		r, s, _ := residentRegistry(t, narrow)
		if _, p := r.coldCandidateLocked(model, []int64{s.Provider}, nil); p != nil {
			t.Errorf("fallback ignored explicit %s", key)
		}
	}
}
