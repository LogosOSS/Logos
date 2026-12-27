package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestVLLMChild(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if os.Getenv("LOGOS_ENGINE_TEST_CHILD") != "yes" || sep < 0 {
		return
	}
	args := os.Args[sep+1:]
	if slices.Contains(args, "fail-model") {
		os.Exit(1)
	}
	pos := slices.Index(args, "--port")
	if pos < 0 {
		os.Exit(2)
	}
	var sleeping atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, os.Getenv("LOGOS_TEST_VERSION_RESPONSE"))
	})
	mux.HandleFunc("/is_sleeping", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"is_sleeping":%t}`, sleeping.Load()) })
	mux.HandleFunc("/sleep", func(w http.ResponseWriter, r *http.Request) { sleeping.Store(true) })
	mux.HandleFunc("/wake_up", func(w http.ResponseWriter, r *http.Request) {
		if message := os.Getenv("LOGOS_TEST_WAKE_FAILURE"); message != "" {
			http.Error(w, message, http.StatusInternalServerError)
			return
		}
		sleeping.Store(false)
	})
	mux.HandleFunc("/reset_mm_cache", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "vllm:num_requests_waiting 3") })
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"loaded-model"}]}`) })
	_ = http.ListenAndServe("127.0.0.1:"+args[pos+1], mux)
	os.Exit(2)
}
func newTestLaneEngine(t *testing.T) (*laneEngine, lane.Config) {
	t.Helper()
	c := settings.Defaults()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	c.Worker.PortStart, c.Worker.PortEnd = port, port
	dir := t.TempDir()
	bin := filepath.Join(dir, "vllm")
	if err = os.WriteFile(bin, []byte("#!/bin/sh\nexec \"$WORKER_ENGINE_TEST_BINARY\" -test.run=^TestVLLMChild$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, prog := range []string{"nvidia-smi", "nvcc", "cc"} {
		if err := os.WriteFile(filepath.Join(dir, prog), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("WORKER_ENGINE_TEST_BINARY", os.Args[0])
	t.Setenv("LOGOS_ENGINE_TEST_CHILD", "yes")
	config, err := lane.Decode(map[string]any{"lane_id": "lane", "model": "loaded-model", "vllm_config": map[string]any{"vllm_binary": bin, "enable_sleep_mode": true}})
	if err != nil {
		t.Fatal(err)
	}
	e := newLaneEngine(c)
	e.gpu = device.NewNvidiaAt(filepath.Join(dir, "nvidia-smi"))
	t.Cleanup(e.Close)
	return e, config
}
func TestLiveLaneDrainsTelemetryAndFailureRollback(t *testing.T) {
	e, c := newTestLaneEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := e.add(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	id := c.LaneID()
	if _, err := e.Acquire(ctx, id); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := e.sleepWake(ctx, id, false, nil); result <- err }()
	for {
		e.mu.Lock()
		trans := e.lanes[id].transition
		changed := e.changed
		e.mu.Unlock()
		if trans == "draining" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-changed:
		}
	}
	if _, err := e.Acquire(ctx, id); err == nil {
		t.Fatal("accepted a request while draining")
	}
	e.Release(id)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if _, err := e.Acquire(ctx, id); err == nil {
		t.Fatal("accepted a request while sleeping")
	}
	if _, err := e.sleepWake(ctx, id, true, nil); err != nil {
		t.Fatal(err)
	}
	resp, err := e.Command(ctx, "get_lanes", nil)
	if err != nil {
		t.Fatal(err)
	}
	state := resp.(map[string]any)["lanes"].([]map[string]any)[0]
	if state["loaded_models"].([]map[string]any)[0]["name"] != "loaded-model" || state["backend_metrics"].(map[string]any)["queue_waiting"] != 3.0 {
		t.Fatal(state)
	}
	if _, err := e.reconfigure(ctx, id, map[string]any{"updates": map[string]any{"model": "fail-model"}}); err == nil {
		t.Fatal("expected start failure")
	}
	if _, err = e.Acquire(ctx, id); err != nil {
		t.Fatalf("old model missing after failed restart: %v", err)
	}
	e.Release(id)
	if err := e.remove(ctx, id, "wrong-model"); err == nil {
		t.Fatal("removed a mismatched model")
	}
	if err := e.remove(ctx, id, "loaded-model"); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(e.cfg.Worker.PortStart))
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
}

func TestExplicitLaneSettingsSurviveRestartsAndModelDefaultChanges(t *testing.T) {
	e, c := newTestLaneEngine(t)
	c.Engine.MaxSeqs = 12
	e.cfg.Engines.VLLM.Overrides = map[string]map[string]any{c.Model: {"max_num_seqs": 256}}
	e.cfg.Engines.VLLM.DisableSleep = true
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	laneID := c.LaneID()
	check := func(status map[string]any, err error, want int) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got := status["lane_config"].(lane.Config)
		if got.Engine.MaxSeqs != want || got.Engine.Sleep {
			t.Fatalf("worker confirmed max_num_seqs=%d sleep=%v, want %d with sleep disabled", got.Engine.MaxSeqs, got.Engine.Sleep, want)
		}
	}
	status, err := e.add(ctx, c, false)
	check(status, err, 256)
	// A forced restart of an untouched lane picks up current defaults, including removals.
	delete(e.cfg.Engines.VLLM.Overrides, c.Model)
	status, err = e.reconfigure(ctx, laneID, map[string]any{"force_restart": true})
	check(status, err, 12)
	e.cfg.Engines.VLLM.Overrides[c.Model] = map[string]any{"max_num_seqs": 256}
	status, err = e.reconfigure(ctx, laneID, map[string]any{"force_restart": true})
	check(status, err, 256)
	trial := map[string]any{"require_idle": true, "updates": map[string]any{"vllm_config": map[string]any{"max_num_seqs": 128}}}
	status, err = e.reconfigure(ctx, laneID, trial)
	check(status, err, 128)
	status, err = e.reconfigure(ctx, laneID, map[string]any{"force_restart": true})
	check(status, err, 128)
	failed := map[string]any{"require_idle": true, "updates": map[string]any{"vllm_config": map[string]any{
		"extra_args": []string{"fail-model"},
	}}}
	if _, err := e.reconfigure(ctx, laneID, failed); err == nil {
		t.Fatal("unlaunchable trial succeeded")
	}
	e.mu.Lock()
	restored := e.lanes[laneID]
	if restored == nil {
		e.mu.Unlock()
		t.Fatal("rollback lost the serving lane")
	}
	status = e.laneStatusLocked(restored)
	e.mu.Unlock()
	check(status, nil, 128)
	reload := map[string]any{"force_restart": true, "from_node_config": true}
	e.cfg.Engines.VLLM.Overrides[c.Model] = map[string]any{"extra_args": []string{"fail-model"}}
	if _, err = e.reconfigure(ctx, laneID, reload); err == nil {
		t.Fatal("unlaunchable node settings succeeded")
	}
	e.cfg.Engines.VLLM.Overrides[c.Model] = map[string]any{"max_num_seqs": 192}
	status, err = e.reconfigure(ctx, laneID, map[string]any{"force_restart": true})
	check(status, err, 128)
	status, err = e.reconfigure(ctx, laneID, reload)
	check(status, err, 192)
	e.cfg.Engines.VLLM.Overrides[c.Model] = map[string]any{"max_num_seqs": 220}
	status, err = e.reconfigure(ctx, laneID, map[string]any{"force_restart": true})
	check(status, err, 220)
	trial["updates"] = map[string]any{"vllm_config": map[string]any{"max_num_seqs": 256}}
	status, err = e.reconfigure(ctx, laneID, trial)
	check(status, err, 256)
}

func TestCrashRecoveryOwnsTheReplacementAndLateRequestRelease(t *testing.T) {
	e, c := newTestLaneEngine(t)
	c.GPUs = "0"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := e.add(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	id := c.LaneID()
	old, err := e.Acquire(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	prior := e.lanes[id]
	// This larger node default applies on a planned placement, after recovery.
	e.cfg.Engines.VLLM.Overrides = map[string]map[string]any{c.Model: {"tensor_parallel_size": 2}}
	e.mu.Unlock()
	if err := prior.process.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-prior.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	e.recoverLanes(ctx, time.Now())
	current, err := e.Acquire(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	old.release()
	_, _, counts, _ := e.BridgeStatus()
	if counts[id] != 1 {
		t.Fatalf("old request modified replacement count: %v", counts)
	}
	current.release()
	if e.lanes[id] == prior {
		t.Fatal("crashed handle retained")
	}
	recovered := e.lanes[id].config
	if recovered.GPUs != "0" || recovered.Engine.TP != 1 {
		t.Fatalf("recovered process moved from its original GPU group: %s TP=%d", recovered.GPUs, recovered.Engine.TP)
	}
}

func TestApplyLanesRejectsPartialChangesAndRestoresServingModel(t *testing.T) {
	e, c := newTestLaneEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	apply := func(rows ...lane.Config) map[string]any {
		t.Helper()
		v, err := e.Command(ctx, "apply_lanes", map[string]any{"lanes": rows})
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}
	if _, err := e.apply(ctx, []lane.Config{c, c}); err == nil {
		t.Fatal("duplicate id accepted")
	}
	e.reserved = []int{0}
	if _, err := e.apply(ctx, []lane.Config{c}); err == nil {
		t.Fatal("reservation ignored")
	}
	e.reserved = nil
	e.calibrating = true
	if answer := apply(c); answer["calibrating"] != true || answer["ok"] != false {
		t.Fatal(answer)
	}
	e.calibrating = false
	for _, op := range []string{"added", "unchanged"} {
		answer := apply(c)
		actions := answer["actions"].([]map[string]string)
		if answer["success"] != true || len(actions) != 1 || actions[0]["action"] != op {
			t.Fatal(answer)
		}
	}
	broken := c
	broken.Model = "fail-model"
	result := apply(broken)
	if result["success"] != false || result["rolled_back"] != true || len(result["errors"].([]string)) == 0 {
		t.Fatal(result)
	}
	if _, err := e.Acquire(ctx, c.LaneID()); err != nil {
		t.Fatal("previous service unavailable", err)
	}
	e.Release(c.LaneID())
	if _, err := e.Command(ctx, "delete_lane", map[string]any{"lane_id": c.LaneID(), "expected_model": broken.Model}); err == nil {
		t.Fatal("stale delete removed restored model")
	}
	if answer := apply(); answer["success"] != true || len(answer["lanes"].([]map[string]any)) != 0 {
		t.Fatal(answer)
	}
}

func TestLaneCommandsRejectInvalidReservationsBeforeLaunch(t *testing.T) {
	e, _ := newTestLaneEngine(t)
	for _, tc := range []struct {
		action string
		params map[string]any
	}{
		{"add_lane", map[string]any{"nightly_restore_mib_by_gpu": map[string]any{"0": 128}}},
		{"add_lane", map[string]any{"nightly_gpu_budget": true, "nightly_restore_mib_by_gpu": "invalid"}},
		{"delete_lane", map[string]any{"expected_model": ""}},
		{"apply_lanes", map[string]any{"lanes": "invalid"}},
		{"apply_lanes", map[string]any{"lanes": []map[string]any{{"model": ""}}}},
		{"unknown", nil},
	} {
		if _, err := e.Command(t.Context(), tc.action, tc.params); err == nil {
			t.Fatalf("accepted %s %v", tc.action, tc.params)
		}
	}
	if len(e.lanes) != 0 {
		t.Fatal("invalid command had side effects")
	}
}

func TestDynamicLayoutReplansGPUSelection(t *testing.T) {
	e, c := newTestLaneEngine(t)
	e.gpu = simulatedInventory(t)
	e.cfg.Worker.GPUs = "0,1"
	e.profiles[c.Model] = map[string]any{"base_residency_mb": 3000.0, "residency_source": "calibrated", "tensor_parallel_size": 1}
	c.GPUs = "0"
	id := c.LaneID()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := e.add(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	update := map[string]any{"vllm_config": map[string]any{"tensor_parallel_size": 2}, "gpu_devices": "0"}
	params := map[string]any{"updates": update}
	if _, err := e.reconfigure(ctx, id, params); err == nil {
		t.Fatal("ignored explicit selection")
	}
	delete(update, "gpu_devices")
	update["vllm_config"] = map[string]any{"tensor_parallel_size": 3}
	if _, err := e.reconfigure(ctx, id, params); err == nil {
		t.Fatal("exceeded worker pool")
	}
	update["vllm_config"] = map[string]any{"tensor_parallel_size": 2}
	status, err := e.reconfigure(ctx, id, params)
	if err != nil {
		t.Fatal(err)
	}
	got := status["lane_config"].(lane.Config)
	if got.GPUs != "0,1" || got.Engine.TP != 2 || got.AutoTP {
		t.Fatalf("incorrect placement: %s TP=%d", got.GPUs, got.Engine.TP)
	}
	status, err = e.reconfigure(ctx, id, map[string]any{"force_restart": true, "from_node_config": true})
	if err != nil {
		t.Fatal(err)
	}
	got = status["lane_config"].(lane.Config)
	if len(lane.Indices(got.GPUs, nil)) != 1 || got.Engine.TP != 1 || !got.AutoTP || status["restarted"] != true {
		t.Fatalf("reload did not restore profile placement: %s TP=%d auto=%v", got.GPUs, got.Engine.TP, got.AutoTP)
	}
}

func TestRustLaneRequiresMatchingAPIIdentityBeforeRouting(t *testing.T) {
	e, config := newTestLaneEngine(t)
	e.version = "0.36.0"
	t.Setenv("LOGOS_VLLM_RUST_AUTO", "1")
	e.profiles[config.Model] = map[string]any{"residency_source": "calibrated", "vllm_api_server": "rust", "tensor_parallel_size": 1}
	for _, response := range []string{
		`{"version":"0.36.0"}`, `{"version":"0.36.0","rust_frontend_version":"other"}`,
		`{"version":"other","rust_frontend_version":"other"}`, `invalid`,
	} {
		t.Setenv("LOGOS_TEST_VERSION_RESPONSE", response)
		if _, err := e.add(t.Context(), config, false); err == nil {
			t.Fatalf("marked lane ready for %s", response)
		}
		if _, err := e.Acquire(t.Context(), config.LaneID()); err == nil {
			t.Fatal("routed a request before Rust identity was verified")
		}
	}
	t.Setenv("LOGOS_TEST_VERSION_RESPONSE", `{"version":"0.36.0","rust_frontend_version":"0.36.0"}`)
	if _, err := e.add(t.Context(), config, false); err != nil {
		t.Fatal(err)
	}
	leased, err := e.Acquire(t.Context(), config.LaneID())
	if err != nil || e.lanes[config.LaneID()].apiServer != "rust" {
		t.Fatalf("acquired lane %+v, error %v", leased, err)
	}
	leased.release()
}

func TestColdAddUsesFreshProfileWhenModelSelectsRust(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rust, stale bool
		wantStart   bool
	}{
		{"stale Rust", true, true, false},
		{"remeasured Rust", true, false, true},
		{"ordinary Python", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := newTestLaneEngine(t)
			e.version = "0.36.0"
			t.Setenv("LOGOS_VLLM_RUST_AUTO", "true")
			server := "python"
			if tc.rust {
				server = "rust"
			}
			e.profiles[c.Model] = map[string]any{
				"residency_source": "calibrated", "base_residency_mb": 2048, "calibration_stale": tc.stale,
				"vllm_api_server": server, "tensor_parallel_size": 1,
			}
			if tc.rust {
				t.Setenv("LOGOS_TEST_VERSION_RESPONSE", `{"version":"0.36.0","rust_frontend_version":"0.36.0"}`)
			} else {
				t.Setenv("LOGOS_TEST_VERSION_RESPONSE", "{\"version\":\"0.36.0\"}")
			}
			_, err := e.Command(t.Context(), "add_lane", map[string]any{"lane_id": "cold", "model": c.Model})
			if !tc.wantStart {
				if err == nil {
					t.Fatal("add_lane started a Rust process with the stale model profile")
				}
				if !strings.Contains(err.Error(), "stale calibration") {
					t.Fatalf("unexpected cold start error: %v", err)
				}
				if e.lanes["cold"] != nil {
					t.Fatal("the rejected cold start claimed the lane")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			lease, err := e.Acquire(t.Context(), "cold")
			e.mu.Lock()
			status := e.laneStatusLocked(e.lanes["cold"])
			e.mu.Unlock()
			if err != nil || status["vllm_api_server"] != server {
				t.Fatalf("acquired lane %+v, error %v", lease, err)
			}
			lease.release()
		})
	}
}

func TestRustIdentityRequiresReachableVersionAndKnownInstallation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/version" {
			t.Errorf("unexpected version check: %s %s", r.Method, r.URL.Path)
		}
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	if err := verifyAPIServer(t.Context(), port, "0.36.0", true); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("version endpoint error was lost: %v", err)
	}
	for _, version := range []string{"", "unknown"} {
		t.Run("installed="+version, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"version":%q,"rust_frontend_version":%q}`, version, version)
			}))
			defer server.Close()
			if err := verifyAPIServer(t.Context(), server.Listener.Addr().(*net.TCPAddr).Port, version, true); err == nil {
				t.Fatal("accepted a Rust server without a known installed version")
			}
		})
	}
}

func TestAutomaticWorkerDoesNotChangeServersOnUnexpectedRustIdentity(t *testing.T) {
	e, c := newTestLaneEngine(t)
	t.Setenv("LOGOS_VLLM_RUST_AUTO", "on")
	e.version = "0.36.0"
	e.profiles[c.Model] = map[string]any{"vllm_api_server": "python", "residency_source": "calibrated", "tensor_parallel_size": 1}
	t.Setenv("LOGOS_TEST_VERSION_RESPONSE", `{"version":"0.36.0","rust_frontend_version":"0.36.0"}`)
	if _, err := e.add(t.Context(), c, false); err == nil || !strings.Contains(err.Error(), "disagrees") {
		t.Fatalf("server choice was not enforced before readiness: %v", err)
	}
}

func TestServerSelectionUsesTheMeasuredLayoutAfterCapabilityOverlay(t *testing.T) {
	t.Setenv("LOGOS_VLLM_RUST_AUTO", "1")
	e, c := newTestLaneEngine(t)
	e.profiles[c.Model] = map[string]any{
		"residency_source": "calibrated", "tensor_parallel_size": 1, "vllm_api_server": "rust",
		"calibrations_by_tp": []any{
			map[string]any{"tp": 1, "vllm_api_server": "rust"},
			map[string]any{"tp": 2, "vllm_api_server": "python"},
		},
	}
	for _, tp := range []int{2, 4, 1} {
		e.cfg.Logos.Overrides[c.Model] = map[string]any{"tensor_parallel_size": tp}
		e.overlayLocked(c.Model)
		profile := e.profiles[c.Model]
		if got, _ := nodeInt(profile["tensor_parallel_size"]); got != tp {
			t.Fatalf("expected TP=%d, got %d", tp, got)
		}
		c.Engine.TP = tp
		launch, err := c.Launch(e.cfg, 11436, profile, 16000, "7.5", "")
		if err != nil || launch.Rust() != (tp == 1) {
			t.Errorf("TP=%d selected Rust=%v, err=%v", tp, launch.Rust(), err)
		}
	}
}
