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
	plan := map[string]any{"extra_args": []string{"--revision=old", "--revision", "pinned"}}
	for range 2 {
		out := e.compatibilityPrecheck(t.Context(), "owner/model", plan)
		if out["model_kind"] != "pooling" || out["weight_bytes"] != 333 || out["kv_per_token_bytes"] != 24576 || out["max_context_length"] != 4096 {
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
	e.calibrate(ctx, session)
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
