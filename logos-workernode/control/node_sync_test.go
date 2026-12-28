package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/settings"
)

func TestCalibrationKeyMatchesExistingCUDAWorkers(t *testing.T) {
	c := settings.Defaults()
	c.Engines.VLLM.Args = []string{"--global"}
	m := settings.ModelEntry{Name: "m", Capability: map[string]any{"extra_args": []any{"--mock", "ø✈𐀀<&>"}, "weight": json.Number("1.0"), "small": json.Number("1e-5"), "enable_prefix_caching": false, "gpu_devices": "1", "nightly_ngram": true}, Overrides: map[string]any{"tensor_parallel_size": 2}}
	s := device.ParseNvidia("0, gpu-a, different, 0, 16384, 0, 40, 100, 8.0\n1, gpu-b, fixture, 0, 24560, 0, 40, 100, 8.0")
	k := calibrationKey(&c, m, s, "0.23.1")
	if k.Hash != "41fcccbcdb514727dd8a21f2711acd7b3868c02d4fb6aff0b94558fce703b1cd" || k.Fingerprint != "8584a5728316135b3cd23270a63ef7e3b2c652ebd84b4c6b85868ffb562e7679" || k.GPUCount != 1 {
		t.Fatalf("key %v, hash %s fingerprint %s count %d", k.Key, k.Hash, k.Fingerprint, k.GPUCount)
	}
}

func TestBootstrapImportsExplicitYAMLAndWaitsForProfiles(t *testing.T) {
	c, err := settings.Decode([]byte("worker:\n  gpu_poll_interval: 4\nlogos:\n  enabled: true\n  capabilities_models: [fixture]\n"))
	if err != nil {
		t.Fatal(err)
	}
	var requests []string
	cfgReads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method != "POST" || body["shared_key"] != "fixture-key" {
			t.Error("wrong bootstrap request")
		}
		action := r.URL.Path[len(nodeAPI):]
		requests = append(requests, action)
		switch action {
		case "node-config":
			cfgReads++
			if cfgReads == 1 {
				fmt.Fprint(w, `{"entries":[],"yaml_imported":false,"revision":0}`)
			} else {
				fmt.Fprint(w, `{"entries":[{"model_name":"fixture","capability":{"kv_cache_memory_bytes":"3G"}}],"revision":1,"yaml_imported":true}`)
			}
		case "node-config/import":
			entries, _ := body["entries"].([]any)
			if len(entries) != 1 || entries[0].(map[string]any)["model_name"] != "fixture" {
				t.Error(body)
			}
			w.WriteHeader(204)
		case "node-settings":
			if !slices.Contains(requests, "node-settings/import") {
				fmt.Fprint(w, `{"settings":{},"yaml_imported":false}`)
			} else {
				fmt.Fprint(w, `{"settings":{"gpu_poll_interval":12},"yaml_imported":true,"revision":3}`)
			}
		case "node-settings/import":
			if !reflect.DeepEqual(body["settings"], map[string]any{"gpu_poll_interval": 4.0}) {
				t.Error(body)
			}
			w.WriteHeader(204)
		case "model-profiles":
			hashes := body["calibration_key_hashes"].(map[string]any)
			if len(hashes["fixture"].(string)) != 64 {
				t.Error(hashes)
			}
			fmt.Fprint(w, `{"profiles":{"fixture":{"sync_revision":8,"base_residency_mb":145,"residency_source":"calibrated"}}}`)
		default:
			t.Error(action)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	e := newLaneEngine(c)
	err = e.syncBootstrap(t.Context(), bridgeConfig{URL: server.URL, Key: "fixture-key", AllowInsecureHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	if e.cfg.Worker.Poll != 12 || e.configRevision != 1 || e.settingsRevision != 3 || !slices.Equal(e.cfg.Logos.Capabilities, []string{"fixture"}) || e.profiles["fixture"]["kv_budget_mb"] != 3072.0 {
		t.Fatal(e.cfg, e.profiles)
	}
	if _, ok := e.cfg.Entries[0].Capability["kv_budget_mb"]; ok {
		t.Fatal("serving budget modified original calibration plan")
	}
	if !slices.Equal(requests, []string{"node-config", "node-config/import", "node-config", "node-settings", "node-settings/import", "node-settings", "model-profiles"}) {
		t.Fatal(requests)
	}
}

func TestRevisionsAreQueuedDuringCalibrationAndRemovedSettingsRestoreYAML(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	push := func(action string, attrs map[string]any) map[string]any {
		t.Helper()
		r, ok, err := e.syncCommand(t.Context(), action, attrs)
		if !ok || err != nil {
			t.Fatal(r, ok, err)
		}
		return r.(map[string]any)
	}
	e.calibrating = true
	for _, rev := range []int{3, 5, 4} {
		r := push("sync_node_settings", map[string]any{"revision": rev, "settings": map[string]any{"gpu_poll_interval": rev + 5, "auto_reboot_on_stuck_gpu": false}})
		if r["deferred"] != true {
			t.Fatal(r)
		}
	}
	if e.cfg.Worker.Poll != 5 {
		t.Fatal(e.cfg.Worker.Poll)
	}
	e.calibrating = false
	e.applyPendingNodeStateLocked()
	if e.cfg.Worker.Poll != 10 || e.settingsRevision != 5 || e.cfg.Worker.AutoReboot {
		t.Fatal(e.cfg.Worker)
	}
	r := push("sync_node_settings", map[string]any{"revision": 6, "settings": map[string]any{"gpu_poll_interval": 999}})
	if e.cfg.Worker.Poll != 10 || !e.cfg.Worker.AutoReboot || !reflect.DeepEqual(r["restart_needed"], []string{"auto_reboot_on_stuck_gpu"}) {
		t.Fatal(e.cfg.Worker, r)
	}
	push("sync_node_settings", map[string]any{"revision": 7, "settings": map[string]any{}})
	if e.cfg.Worker.Poll != 5 {
		t.Fatal(e.cfg.Worker.Poll)
	}
	r = push("sync_node_config", map[string]any{"entries": 7})
	if r["ok"] != false {
		t.Fatal(r)
	}
}

func TestPerformanceScoreAppliesLiveAndFallsBackToYAML(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	push := func(rev int, values map[string]any) map[string]any {
		t.Helper()
		r, ok, err := e.syncCommand(t.Context(), "sync_node_settings", map[string]any{"revision": rev, "settings": values})
		if !ok || err != nil {
			t.Fatal(r, ok, err)
		}
		return r.(map[string]any)
	}
	r := push(1, map[string]any{"gpu_performance_score": 40})
	if e.cfg.Worker.Performance != 40 || r["restart_needed"] != nil && len(r["restart_needed"].([]string)) != 0 {
		t.Fatal(e.cfg.Worker.Performance, r)
	}
	push(2, map[string]any{"gpu_performance_score": 0})
	if e.cfg.Worker.Performance != 40 {
		t.Fatal("an unusable score must leave the current value", e.cfg.Worker.Performance)
	}
	push(3, map[string]any{"gpu_performance_score": 20})
	push(4, map[string]any{})
	if e.cfg.Worker.Performance != 100 {
		t.Fatal(e.cfg.Worker.Performance)
	}
}

func TestLogosIntervalsNeedARestartAndReturnToYAML(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	push := func(rev int, values map[string]any) map[string]any {
		t.Helper()
		r, ok, err := e.syncCommand(t.Context(), "sync_node_settings", map[string]any{"revision": rev, "settings": values})
		if !ok || err != nil {
			t.Fatal(r, ok, err)
		}
		return r.(map[string]any)
	}
	r := push(1, map[string]any{"heartbeat_interval_seconds": 10, "reconnect_backoff_seconds": 6, "status_refresh_interval_seconds": 30, "vllm_metrics_interval_seconds": 45})
	l := e.cfg.Logos
	if l.Heartbeat != 10 || l.Reconnect != 6 || l.Refresh != 30 || l.Metrics != 45 {
		t.Fatal(l)
	}
	want := []string{"heartbeat_interval_seconds", "reconnect_backoff_seconds", "status_refresh_interval_seconds", "vllm_metrics_interval_seconds"}
	if !reflect.DeepEqual(r["restart_needed"], want) {
		t.Fatal(r["restart_needed"])
	}
	push(2, map[string]any{"heartbeat_interval_seconds": 16, "reconnect_backoff_seconds": 0})
	l = e.cfg.Logos
	if l.Heartbeat != 10 || l.Reconnect != 6 || l.Refresh != 15 || l.Metrics != 15 {
		t.Fatal("unusable values keep the current setting and missing keys return to the YAML value", l)
	}
}

func TestPrefetchFlagAppliesAtOnceAndReturnsToYAML(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	push := func(rev int, values map[string]any) map[string]any {
		t.Helper()
		r, ok, err := e.syncCommand(t.Context(), "sync_node_settings", map[string]any{"revision": rev, "settings": values})
		if !ok || err != nil {
			t.Fatal(r, ok, err)
		}
		return r.(map[string]any)
	}
	r := push(1, map[string]any{"prefetch_missing_models": false})
	if e.cfg.Worker.Prefetch || r["restart_needed"] != nil && len(r["restart_needed"].([]string)) != 0 {
		t.Fatal(e.cfg.Worker.Prefetch, r)
	}
	push(2, map[string]any{"prefetch_missing_models": "no"})
	if e.cfg.Worker.Prefetch {
		t.Fatal("a value that is not a boolean must leave the setting as it is")
	}
	push(3, map[string]any{})
	if !e.cfg.Worker.Prefetch {
		t.Fatal("removing the setting must bring back the YAML value")
	}
}

func TestEngineSettingsApplyNormalizeAndReturnToYAML(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	push := func(rev int, values map[string]any) map[string]any {
		t.Helper()
		r, ok, err := e.syncCommand(t.Context(), "sync_node_settings", map[string]any{"revision": rev, "settings": values})
		if !ok || err != nil {
			t.Fatal(r, ok, err)
		}
		return r.(map[string]any)
	}
	v := &e.cfg.Engines.VLLM
	r := push(1, map[string]any{
		"disable_sleep_mode": true, "nccl_p2p_available": true, "sharded_checkpoint_enabled": false,
		"sharded_checkpoint_convert_on_spawn": false, "flashinfer_loglevel": 5,
		"sharded_checkpoint_min_tensor_parallel_size": 4, "sharded_checkpoint_max_file_size_bytes": float64(1 << 30),
		"nccl_debug": " info ", "nccl_debug_subsys": "init, coll", "allowed_media_domains": []any{"Media.Example.com", "media.example.com"},
	})
	if !v.DisableSleep || !v.NCCLP2P || v.Shard || v.ConvertOnSpawn || v.FlashinferLogLevel != 5 || v.ShardMinTP != 4 || v.ShardBytes != 1<<30 {
		t.Fatal(*v)
	}
	if v.NCCLDebug != "INFO" || v.NCCLSubsystem != "INIT,COLL" || !reflect.DeepEqual(v.Domains, []string{"media.example.com"}) {
		t.Fatal(v.NCCLDebug, v.NCCLSubsystem, v.Domains)
	}
	if !reflect.DeepEqual(r["restart_needed"], []string{"allowed_media_domains"}) {
		t.Fatal(r["restart_needed"])
	}
	push(2, map[string]any{
		"disable_sleep_mode": true, "nccl_p2p_available": true, "sharded_checkpoint_enabled": false,
		"sharded_checkpoint_convert_on_spawn": false, "flashinfer_loglevel": 11, "sharded_checkpoint_min_tensor_parallel_size": 1,
		"nccl_debug": "LOUD", "nccl_debug_subsys": "INIT,NOPE", "allowed_media_domains": []any{"https://bad.example/x"},
	})
	if v.FlashinferLogLevel != 5 || v.ShardMinTP != 4 || v.NCCLDebug != "INFO" || v.NCCLSubsystem != "INIT,COLL" || !reflect.DeepEqual(v.Domains, []string{"media.example.com"}) {
		t.Fatal("an unusable value must leave the current setting", *v)
	}
	push(3, map[string]any{})
	d := settings.Defaults().Engines.VLLM
	if v.DisableSleep != d.DisableSleep || v.NCCLP2P != d.NCCLP2P || v.Shard != d.Shard || v.FlashinferLogLevel != d.FlashinferLogLevel || v.ShardBytes != d.ShardBytes || v.NCCLDebug != d.NCCLDebug || len(v.Domains) != 0 {
		t.Fatal("removed settings must bring back the YAML values", *v)
	}
}

func TestProfileSyncRefreshesFlagsKeepsNewerLocalMeasurement(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	e.cfg.Logos.Configured = []string{"m"}
	r := func(rev int, base float64, flag bool) []string {
		return e.syncProfilesLocked(map[string]any{"m": map[string]any{"sync_revision": rev, "base_residency_mb": base, "calibration_stale": flag}})
	}
	if !slices.Equal(r(2, 32, false), []string{"m"}) || !slices.Equal(e.cfg.Logos.Capabilities, []string{"m"}) {
		t.Fatal(e.profiles)
	}
	if len(r(1, 1, true)) > 0 {
		t.Fatal(e.profiles)
	}
	p := e.profiles["m"]
	p["base_residency_mb"] = 64.0
	if len(r(2, 1, true)) == 0 || p["base_residency_mb"] != 64.0 || p["calibration_stale"] != true {
		t.Fatal(p)
	}
	p["calibration_origin"] = "local"
	if len(r(2, 1, false)) > 0 || p["calibration_stale"] != true {
		t.Fatal(p)
	}
	if len(r(3, 128, false)) == 0 || e.profiles["m"]["base_residency_mb"] != 128.0 {
		t.Fatal(e.profiles)
	}
}

func TestBootstrapRetriesCancelledByShutdown(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	err := retryBootstrap(ctx, "node-config", func() error { stop(); return fmt.Errorf("unavailable") })
	if err != context.Canceled {
		t.Fatal(err)
	}
}

func TestNodeConfigValidationUsesLaunchSchemaAndNamesSimilarSettings(t *testing.T) {
	entries := []any{map[string]any{"model_name": "m", "overrides": map[string]any{"max_modell_len": 8192, "calibration_max_num_seqs": "broken", "zzzzzz": 1}}}
	got := validateNodeEntries(entries)
	want := []string{"m: calibration_max_num_seqs: must be an integer", "m: max_modell_len: unknown setting (did you mean max_model_len?)", "m: zzzzzz: unknown setting"}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
}

func TestRemovingProfileOverrideRestoresCurrentCoreMeasurement(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != nodeAPI+"model-profiles" {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, `{"profiles":{"m":{"sync_revision":4,"base_residency_mb":44,"residency_source":"calibrated"}}}`)
	}))
	defer server.Close()
	cfg := settings.Defaults()
	cfg.Logos.URL = server.URL
	cfg.Logos.Key = "fixture"
	cfg.Logos.Insecure = true
	e := newLaneEngine(cfg)
	e.applyConfigLocked([]settings.ModelEntry{{Name: "m", Capability: map[string]any{"base_residency_mb": 99}}}, 1, false)
	if e.profiles["m"]["base_residency_mb"] != 99.0 {
		t.Fatal(e.profiles)
	}
	result, _, err := e.syncCommand(t.Context(), "sync_node_config", map[string]any{"revision": 2, "entries": []any{map[string]any{"model_name": "m"}}})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := nodeInt(e.profiles["m"]["base_residency_mb"])
	if result.(map[string]any)["applied"] != true || v != 44 || e.profiles["m"]["residency_source"] != "calibrated" {
		t.Fatal(e.profiles, result)
	}
}

func TestTheBridgeTakesTheIntervalsAndMediaHostsThatLogosStores(t *testing.T) {
	c, err := settings.Decode([]byte("logos:\n  enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	e := newLaneEngine(c)
	defer e.Close()
	e.mu.Lock()
	e.applySettingsLocked(map[string]any{
		"heartbeat_interval_seconds":      7,
		"reconnect_backoff_seconds":       11,
		"status_refresh_interval_seconds": 13,
		"vllm_metrics_interval_seconds":   17,
		"allowed_media_domains":           []any{"media.example.com"},
	}, 3)
	e.mu.Unlock()

	got := bridgeSettingsFrom(e, bridgeConfig{URL: "u", Key: "k", Heartbeat: time.Second})
	if got.Heartbeat != 7*time.Second || got.Reconnect != 11*time.Second || got.Refresh != 13*time.Second || got.Metrics != 17*time.Second {
		t.Fatal("the intervals come from the stored settings", got)
	}
	if !slices.Equal(got.AllowedMediaDomains, []string{"media.example.com"}) || got.URL != "u" || got.Key != "k" {
		t.Fatal("the media hosts come from the stored settings and the rest stays", got)
	}
}
