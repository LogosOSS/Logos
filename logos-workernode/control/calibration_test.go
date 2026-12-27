package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestSweepRespectsPlacementAndKeepsMeasurementsByTP(t *testing.T) {
	var attempted []int
	run := func(ctx context.Context, p map[string]any, level int, p2p bool, dir string) (probeMeasurement, error) {
		tp := p["tensor_parallel_size"].(int)
		attempted = append(attempted, tp)
		if p["gpu_devices"] != "1,2,4,5" || level != 1 || !p2p {
			t.Fatal(p, level, p2p)
		}
		success := len(attempted) > 1 && tp >= 2
		return probeMeasurement{map[string]any{"success": success}, map[string]any{"tensor_parallel_size": tp, "calibrations_by_tp": []any{map[string]any{"tp": tp}}}}, nil
	}
	r, err := sweepTP(t.Context(), map[string]any{"model": "test/model", "gpu_devices": "1,2,4,5", "_hf_max_tp_ceiling": 2}, 4, 1, true, t.TempDir(), run)
	if err != nil || !slices.Equal(attempted, []int{2, 4, 2, 1}) || r.Profile["tensor_parallel_size"] != 2 {
		t.Fatal(err, attempted, r)
	}
	samples := r.Profile["calibrations_by_tp"].([]any)
	if len(samples) != 2 || samples[0].(map[string]any)["tp"] != 2 || samples[1].(map[string]any)["tp"] != 4 {
		t.Fatal(samples)
	}
}

func TestSweepStopsOnVRAMExhaustionAndCancellation(t *testing.T) {
	count := 0
	attempt := func(ctx context.Context, p map[string]any, level int, p2p bool, dir string) (probeMeasurement, error) {
		count++
		return probeMeasurement{map[string]any{"success": false, "capacity_oom": true}, nil}, nil
	}
	p := map[string]any{"model": "fixture", "gpu_devices": "0,1"}
	_, err := sweepTP(t.Context(), p, 2, 0, false, t.TempDir(), attempt)
	if err != nil || count != 1 {
		t.Fatal(err, count)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = sweepTP(ctx, p, 2, 0, false, t.TempDir(), attempt)
	if err != context.Canceled || count != 1 {
		t.Fatal(err, count)
	}
}

func TestHubMetadataUsesConfiguredRevisionAndCachesClassification(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing Hub fixture token")
		}
		switch r.URL.Path {
		case "/api/models/owner/model/revision/pinned":
			if r.URL.Query().Get("blobs") != "true" {
				t.Error(r.URL)
			}
			fmt.Fprint(w, `{"pipeline_tag":"feature-extraction","siblings":[{"rfilename":"weights.safetensors.index.json"},{"rfilename":"w1.safetensors","size":111},{"rfilename":"w2.safetensors","size":222},{"rfilename":"other.safetensors","size":999}]}`)
		case "/owner/model/resolve/pinned/weights.safetensors.index.json":
			fmt.Fprint(w, `{"weight_map":{"a":"w1.safetensors","b":"w2.safetensors"}}`)
		case "/owner/model/resolve/pinned/config.json":
			fmt.Fprint(w, `{"max_position_embeddings":2048,"rope_scaling":{"type":"yarn","original_max_position_embeddings":2048,"factor":2},"num_hidden_layers":12,"num_attention_heads":8,"num_key_value_heads":4,"hidden_size":1024,"torch_dtype":"bfloat16","architectures":["Whisper"]}`)
		default:
			t.Error(r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	t.Setenv("HF_ENDPOINT", server.URL)
	t.Setenv("HF_HUB_OFFLINE", "0")
	t.Setenv("HF_TOKEN", "synthetic")
	t.Setenv("LOGOS_STATE_DIR", t.TempDir())
	e := newLaneEngine(settings.Defaults())
	e.gpu = simulatedInventory(t)
	plan := map[string]any{"extra_args": []string{"--revision=old", "--revision", "pinned"}, "dtype": "bfloat16"}
	for range 2 {
		out := e.compatibilityPrecheck(t.Context(), "owner/model", plan)
		if out["hardware_max_tp"] != 2 || out["fit_tp_current"] != 1 || out["model_kind"] != "pooling" || out["weight_bytes"] != 333 || out["kv_per_token_bytes"] != 24576 || out["max_context_length"] != 4096 {
			t.Fatal(out)
		}
	}
	if requests.Load() != 3 {
		t.Fatal(requests.Load())
	}
	if feasibleTP(4<<30, 1400, 2, 3, 0, 0) != nil || feasibleTP(4<<30, 1800, 2, 3, 0, 0) != 3 {
		t.Fatal("configured non-power-of-two placement lost")
	}
}

func TestSessionNoCandidatesEmitsTerminalAndKeepsTheWorkerUsable(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &activeCalibration{cancel: cancel, done: make(chan struct{}), level: 0}
	e.calSession = session
	e.calibrating = true
	e.calibrate(ctx, session, runVLLMProbe)
	if e.calSession != nil || e.calibrating || len(e.events) != 2 || e.events[0]["event"] != "calibration_session_started" || e.events[1]["event"] != "calibration_session_finished" {
		t.Fatal(e.events)
	}
	out, ok, err := e.calibrationCommand(t.Context(), "stop_calibration_session", nil)
	if !ok || err != nil || out.(map[string]any)["was_active"] != false {
		t.Fatal(out, err)
	}
}

func TestCalibrationLogsReturnOnlyBoundedTail(t *testing.T) {
	t.Setenv("LOGOS_STATE_DIR", t.TempDir())
	dir := logDirectory()
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	name := "owner/model"
	path := filepath.Join(dir, "owner__model.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 280)+"FINAL"), 0640); err != nil {
		t.Fatal(err)
	}
	tail := calibrationLogTail(name, 96)
	if len(tail) != 96 || !strings.HasPrefix(tail, "... [truncated,") || !strings.HasSuffix(tail, "FINAL") {
		t.Fatal(tail)
	}
	if b, err := json.Marshal(tail); err != nil || len(b) == 0 {
		t.Fatal(err)
	}
}

func TestQwenHostTableDoesNotInflateGPUParallelism(t *testing.T) {
	const gib = 1 << 30
	index := map[string]any{"weight_map": map[string]any{"model.ple_embedding.weight": "host.safetensors", "dense.weight": "gpu.safetensors", "other.ple_embedding.weight": "mixed.safetensors", "lm_head.weight": "mixed.safetensors"}}
	sizes := map[string]int{"host.safetensors": 38 * gib, "gpu.safetensors": 65 * gib, "mixed.safetensors": 2 * gib}
	cfg := map[string]any{"architectures": []any{"Qwen4MoeForConditionalGeneration"}, "text_config": map[string]any{"ple_layer_ids": []any{0, 5}}}
	got := hostTableBytes(cfg, index, sizes)
	if got != 38*gib || feasibleTP(105*gib-got, 80*1024, 4, 0, 500, 8) != 1 || feasibleTP(105*gib, 80*1024, 4, 0, 500, 8) != 2 {
		t.Fatalf("host weights=%d", got)
	}
	delete(sizes, "host.safetensors")
	if n := hostTableBytes(cfg, index, sizes); n != 0 {
		t.Fatal(n)
	}
	sizes["host.safetensors"] = 38 * gib
	cfg["architectures"] = []any{"GenericMoe"}
	if n := hostTableBytes(cfg, index, sizes); n != 0 {
		t.Fatal(n)
	}
	cfg["architectures"] = []any{"Qwen4ExpForCausalLM"}
	delete(cfg, "text_config")
	if n := hostTableBytes(cfg, index, sizes); n != 0 {
		t.Fatal(n)
	}
}

func simulatedInventory(t *testing.T) *device.Sampler {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "nvidia-smi")
	const report = `#!/bin/sh
echo "0,GPU-a,fixture,500,16000,1,35,85,8.6"
echo "1,GPU-b,fixture,500,16000,1,35,85,8.6"
echo "2,GPU-c,fixture,500,16000,1,35,85,8.6"
`
	if err := os.WriteFile(bin, []byte(report), 0700); err != nil {
		t.Fatal(err)
	}
	sampler := device.NewNvidiaAt(bin)
	if !sampler.Poll(t.Context()) {
		t.Fatal("failed to sample test devices")
	}
	return sampler
}

func TestCalibrationReservesIdleSliceAndFencesConcurrentLaunches(t *testing.T) {
	e, c := newTestLaneEngine(t)
	e.gpu = simulatedInventory(t)
	c.GPUs = "0"
	if _, err := e.add(t.Context(), c, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.acquireCalibrationSlice(t.Context(), []int{4}); err == nil {
		t.Fatal("accepted nonexistent device")
	}
	first, err := e.acquireCalibrationSlice(t.Context(), nil)
	if err != nil || !slices.Equal(first, []int{1, 2}) {
		t.Fatal(first, err)
	}
	if _, err = e.acquireCalibrationSlice(t.Context(), nil); err == nil {
		t.Fatal("overlapping reservations")
	}
	if _, err = e.Acquire(t.Context(), c.LaneID()); err != nil {
		t.Fatal(err)
	}
	e.Release(c.LaneID())
	e.releaseCalibrationSlice()
	second, err := e.acquireCalibrationSlice(t.Context(), []int{0})
	if err != nil || !slices.Contains(second, 0) {
		t.Fatal(second, err)
	}
	e.releaseCalibrationSlice()
	if _, err = e.Acquire(t.Context(), c.LaneID()); err == nil {
		t.Fatal("displaced lane still admits work")
	}
}

func TestCalibrationSessionPublishesSuccessAndRejectsUnsupportedModels(t *testing.T) {
	t.Setenv("LOGOS_STATE_DIR", t.TempDir())
	t.Setenv("HF_HUB_OFFLINE", "1")
	e := newLaneEngine(settings.Defaults())
	e.gpu = simulatedInventory(t)
	e.cfg.Logos.Configured = []string{"fixture/excluded", "fixture/skipped", "fixture/measured", "fixture/rejected"}
	rust := map[string]any{"env_overrides": map[string]any{"VLLM_USE_RUST_FRONTEND": "1"}}
	e.cfg.Entries = []settings.ModelEntry{{Name: "fixture/measured", Overrides: rust}}
	e.cfg.Engines.VLLM.Overrides = map[string]map[string]any{"fixture/measured": rust}
	e.profiles["fixture/measured"] = map[string]any{"calibration_stale": true}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &activeCalibration{cancel: cancel, done: make(chan struct{}), level: 1, only: e.cfg.Logos.Configured[1:], skip: []string{"fixture/skipped"}}
	e.calSession, e.calibrating = s, true
	probe := func(ctx context.Context, plan map[string]any, level int, p2p bool, dir string) (probeMeasurement, error) {
		name := plan["model"].(string)
		if plan["gpu_devices"] != "0,1" || level != 1 {
			t.Fatalf("plan=%v level=%d", plan, level)
		}
		switch name {
		case "fixture/measured":
			if !lane.ModelRustText(plan) {
				t.Fatal("the requested recalibration lost the Rust model setting")
			}
			return probeMeasurement{map[string]any{"success": true, "base_residency_mb": 1200, "tensor_parallel_size": plan["tensor_parallel_size"]}, map[string]any{"base_residency_mb": 1200, "tensor_parallel_size": plan["tensor_parallel_size"]}}, nil
		case "fixture/rejected":
			if err := os.WriteFile(modelLog(dir, name), []byte("unsupported engine"), 0600); err != nil {
				t.Fatal(err)
			}
			return probeMeasurement{Result: map[string]any{"success": false, "unsupported_reason": "fixture architecture"}}, nil
		default:
			t.Fatalf("unexpected probe for %s", name)
			return probeMeasurement{}, nil
		}
	}
	e.calibrate(ctx, s, probe)
	p := e.profiles["fixture/measured"]
	if e.calibrating || e.calSession != nil || p["calibration_origin"] != "local" || p["tensor_parallel_size"] != 1 || p["base_residency_mb"] != 1200 || p["calibration_stale"] != false {
		t.Fatal(p, e.events)
	}
	if rejected := e.profiles["fixture/rejected"]; rejected["calibration_unsupported"] != true || rejected["calibration_unsupported_reason"] != "fixture architecture" {
		t.Fatal(rejected)
	}
	if e.events[len(e.events)-1]["event"] != "calibration_session_finished" {
		t.Fatal(e.events)
	}
	out, ok, err := e.calibrationCommand(t.Context(), "get_calibration_log", map[string]any{"model_name": "fixture/rejected"})
	if err != nil || !ok || out.(map[string]any)["log_text"] != "unsupported engine" {
		t.Fatal(out, err)
	}
	if _, err := e.acquireCalibrationSlice(t.Context(), nil); err != nil {
		t.Fatal("session retained GPU reservation", err)
	}
	e.releaseCalibrationSlice()
}

func TestProfileSelectionRequiresMatchingParallelismAndCache(t *testing.T) {
	const key = "kv_cache_to_max_model_len_pairs"
	samples := []any{map[string]any{"kv_mb": "512", "max_model_len": 1024, "parallelity": 2}, map[string]any{"kv_mb": 1024, "max_model_len": 4096}, map[string]any{"kv_mb": 0, "max_model_len": 8192}}
	value, ok := profileValue(key, samples)
	if !ok || len(value.([]any)) != 2 || value.([]any)[0].(map[string]any)["parallelity"] != 2.0 {
		t.Fatal(value)
	}
	p := map[string]any{"calibrations_by_tp": []any{map[string]any{"tp": 2, "min_kv_cache_mb": 512, "max_kv_cache_mb": 1024, key: value}}}
	for _, tc := range []struct {
		tp     int
		kv     string
		length int
		want   bool
	}{
		{2, "512M", 1024, true}, {1, "512M", 1024, false}, {2, "256M", 1024, false}, {2, "2G", 1024, false}, {2, "768M", 2048, false}, {2, "1G", 4096, true}, {2, "1G", 4097, false},
	} {
		if got := selectionCovered(p, map[string]any{"tensor_parallel_size": tc.tp, "kv_cache_memory_bytes": tc.kv, "max_model_len": tc.length}); got != tc.want {
			t.Error(tc, got)
		}
	}
	if selectionCovered(map[string]any{"tensor_parallel_size": 1}, map[string]any{"tensor_parallel_size": 2}) {
		t.Error("wrong legacy parallelism accepted")
	}
}

func TestCalibrationCancellationReleasesPendingReservation(t *testing.T) {
	t.Setenv("LOGOS_STATE_DIR", t.TempDir())
	t.Setenv("HF_HUB_OFFLINE", "1")
	started := make(chan struct{})
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != nodeAPI+"calibration-reservation" {
			t.Error(r.URL.Path)
			w.WriteHeader(404)
			return
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-unblock:
		}
	}))
	defer server.Close()
	defer close(unblock)
	cfg := settings.Defaults()
	cfg.Logos.URL = server.URL
	cfg.Logos.Key = "fixture"
	cfg.Logos.Insecure = true
	cfg.Logos.Configured = []string{"fixture/model"}
	e := newLaneEngine(cfg)
	e.gpu = simulatedInventory(t)
	e.health = (&device.Sampler{}).LiveHealth()
	defer e.closeCalibration()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if _, err := e.Command(ctx, "start_calibration_session", map[string]any{"sleep_level": "bad"}); err == nil {
		t.Fatal("invalid sleep level")
	}
	call := func(action string, ok bool) map[string]any {
		t.Helper()
		value, err := e.Command(ctx, action, map[string]any{"sleep_level": 2, "models": []string{"fixture/model"}})
		if err != nil || value.(map[string]any)["ok"] != ok {
			t.Fatal(action, value, err)
		}
		return value.(map[string]any)
	}
	if res := call("start_calibration_session", true); res["sleep_level"] != 2 {
		t.Fatal(res)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	call("start_calibration_session", false)
	if res := call("stop_calibration_session", true); res["was_active"] != true {
		t.Fatal(res)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.calibrating || e.calSession != nil || len(e.reserved) != 0 || e.events[len(e.events)-1]["event"] != "calibration_session_cancelled" {
		t.Fatal(e.events)
	}
}
