package worker

import (
	"testing"
	"testing/synctest"
	"time"
)

// A CUDA context may release memory after its lane has disappeared. Only a
// new worker report can make that space available for placement.
func TestColdCapacityFollowsReportedMemory(t *testing.T) {
	for _, mode := range []string{"metal", "nvidia"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				data := coldFixture()
				gpu := map[string]any{"memory_free_mb": 3000, "memory_total_mb": 28700, "health": "ok"}
				devices := map[string]any{"mode": mode, "devices": []any{gpu}, "free_memory_mb": 3000, "total_memory_mb": 28700}
				data["devices"] = devices
				data["model_profiles"] = map[string]any{"org/model": map[string]any{"engine": "vllm", "residency_source": "calibrated", "base_residency_mb": 25000, "loaded_vram_mb": 20000, "tensor_parallel_size": 1, "kv_budget_mb": 2048}}
				r, s, start := residentRegistry(t, data)
				r.coldApply = false
				candidate := func() *coldProposal {
					r.mu.Lock()
					defer r.mu.Unlock()
					_, plan := r.coldCandidateLocked("org/model", []int64{7}, nil)
					return plan
				}
				if plan := candidate(); plan != nil || time.Since(start) != 0 {
					t.Fatal("blocked or proposed a placement without free memory", plan)
				}
				r.mu.Lock()
				changed := r.changeLocked()
				r.mu.Unlock()
				time.Sleep(2 * time.Second)
				if plan := candidate(); plan != nil {
					t.Fatal("elapsed time alone released VRAM", plan)
				}
				gpu["memory_free_mb"], devices["free_memory_mb"] = 28700, 28700
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, data)}); err != nil {
					t.Fatal(err)
				}
				select {
				case <-changed:
				default:
					t.Fatal("status update did not wake the scheduler")
				}
				if got := candidate(); (got != nil) != (mode == "nvidia") {
					t.Fatalf("unexpected cold placement after release: %+v", got)
				}
			})
		})
	}
}
