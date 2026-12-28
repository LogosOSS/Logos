package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type fakeNodeSettings struct {
	settings map[string]json.RawMessage
	err      error
}

func (f *fakeNodeSettings) Settings(context.Context, int64) (NodeSettings, error) {
	return NodeSettings{Settings: f.settings}, f.err
}
func (f *fakeNodeSettings) ImportSettings(_ context.Context, id int64, m map[string]json.RawMessage) (bool, error) {
	if id != 3 {
		return false, errors.New("wrong node")
	}
	f.settings = m
	return true, f.err
}
func TestNodeSettingsThroughOwnKey(t *testing.T) {
	f := &fakeNodeSettings{}
	a := API{NodeSettings: f, Identities: repository{}, AllowInsecure: true}
	m := http.NewServeMux()
	a.Routes(m)
	check := func(path, body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(http.MethodPost, nodePath+path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatal(w.Code, w.Body)
		}
	}
	check("node-settings", `{}`, 422)
	check("node-settings", `{"shared_key":"invalid"}`, 404)
	check("node-settings/import", `{"shared_key":"worker-key","settings":null}`, 422)
	check("node-settings/import", `{"shared_key":"worker-key","settings":{"gpu_devices":"all","new_unknown":5,"gpu_poll_interval":7,"global_extra_args":"`+strings.Repeat("ü", 11000)+`"}}`, 200)
	if len(f.settings) != 2 || string(f.settings["gpu_devices"]) != `"all"` {
		t.Fatal(f)
	}
	check("node-settings", `{"shared_key":"worker-key"}`, 200)
	f.err = errors.New("offline")
	check("node-settings", `{"shared_key":"worker-key"}`, 503)
	check("node-settings/import", `{"shared_key":"worker-key"}`, 503)
	a.AllowInsecure = false
	check("node-settings", `{"shared_key":"worker-key"}`, 400)
}
func TestPythonSettingsJSONBudget(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		size int
	}{
		{`[]`, 2}, {`{}`, 2}, {`[false,null,true]`, 19}, {`{"ä":["𝇛",1]}`, 31}, {`["\u0003","\n"]`, 16}, {`"\u007f"`, 8}, {`1e4`, 7}, {`1.50`, 3}, {`-0`, 1}, {`1e-9`, 5},
	} {
		if got := pythonJSONSize(json.RawMessage(tc.raw)); got != tc.size {
			t.Errorf("%s: got %d want %d", tc.raw, got, tc.size)
		}
	}
}

func TestPerformanceScoreIsImportedAndValidated(t *testing.T) {
	f := &fakeNodeSettings{}
	a := API{NodeSettings: f, Identities: repository{}, AllowInsecure: true}
	m := http.NewServeMux()
	a.Routes(m)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(http.MethodPost, nodePath+"node-settings/import", strings.NewReader(`{"shared_key":"worker-key","settings":{"gpu_performance_score":40}}`)))
	if w.Code != 200 || string(f.settings["gpu_performance_score"]) != "40" {
		t.Fatal(w.Code, f.settings)
	}
	for raw, bad := range map[string]bool{"1": false, "10000": false, "0": true, "10001": true, `"40"`: true, "4.5": true} {
		problems := settingProblems(map[string]json.RawMessage{"gpu_performance_score": json.RawMessage(raw)})
		if (len(problems) > 0) != bad {
			t.Fatal(raw, problems)
		}
	}
}

func TestIntervalSettingsAreImportedAndBounded(t *testing.T) {
	f := &fakeNodeSettings{}
	a := API{NodeSettings: f, Identities: repository{}, AllowInsecure: true}
	m := http.NewServeMux()
	a.Routes(m)
	body := `{"shared_key":"worker-key","settings":{"heartbeat_interval_seconds":5,"reconnect_backoff_seconds":3,"status_refresh_interval_seconds":15,"vllm_metrics_interval_seconds":15,"unknown_interval":1}}`
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(http.MethodPost, nodePath+"node-settings/import", strings.NewReader(body)))
	if w.Code != 200 || len(f.settings) != 4 {
		t.Fatal(w.Code, f.settings)
	}
	for key, limit := range map[string]int{"heartbeat_interval_seconds": 15, "reconnect_backoff_seconds": 300, "status_refresh_interval_seconds": 300, "vllm_metrics_interval_seconds": 300} {
		for value, bad := range map[int]bool{1: false, limit: false, 0: true, limit + 1: true} {
			problems := settingProblems(map[string]json.RawMessage{key: json.RawMessage(strconv.Itoa(value))})
			if (len(problems) > 0) != bad {
				t.Fatal(key, value, problems)
			}
		}
	}
}

func TestPrefetchFlagIsImportedAndMustBeBoolean(t *testing.T) {
	f := &fakeNodeSettings{}
	a := API{NodeSettings: f, Identities: repository{}, AllowInsecure: true}
	m := http.NewServeMux()
	a.Routes(m)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(http.MethodPost, nodePath+"node-settings/import", strings.NewReader(`{"shared_key":"worker-key","settings":{"prefetch_missing_models":false}}`)))
	if w.Code != 200 || string(f.settings["prefetch_missing_models"]) != "false" {
		t.Fatal(w.Code, f.settings)
	}
	for raw, bad := range map[string]bool{"true": false, "false": false, `"yes"`: true, "1": true} {
		if problems := settingProblems(map[string]json.RawMessage{"prefetch_missing_models": json.RawMessage(raw)}); (len(problems) > 0) != bad {
			t.Fatal(raw, problems)
		}
	}
}

func TestEngineSettingsAreImportedAndValidated(t *testing.T) {
	f := &fakeNodeSettings{}
	a := API{NodeSettings: f, Identities: repository{}, AllowInsecure: true}
	m := http.NewServeMux()
	a.Routes(m)
	body := `{"shared_key":"worker-key","settings":{"disable_sleep_mode":true,"nccl_p2p_available":false,"nccl_debug":"WARN","nccl_debug_subsys":"INIT,COLL","flashinfer_loglevel":3,"allowed_media_domains":["media.example.com"],"sharded_checkpoint_enabled":true,"sharded_checkpoint_convert_on_spawn":false,"sharded_checkpoint_min_tensor_parallel_size":2,"sharded_checkpoint_max_file_size_bytes":5368709120,"metrics_path":"/x","flashinfer_logdest":"/etc/x"}}`
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(http.MethodPost, nodePath+"node-settings/import", strings.NewReader(body)))
	if w.Code != 200 || len(f.settings) != 10 {
		t.Fatal(w.Code, len(f.settings), f.settings)
	}
	for _, tc := range []struct {
		key, raw string
		bad      bool
	}{
		{"disable_sleep_mode", "true", false}, {"disable_sleep_mode", `"yes"`, true},
		{"nccl_debug", `""`, false}, {"nccl_debug", `"info"`, false}, {"nccl_debug", `"LOUD"`, true}, {"nccl_debug", "1", true},
		{"nccl_debug_subsys", `"INIT, COLL"`, false}, {"nccl_debug_subsys", `""`, false}, {"nccl_debug_subsys", `"INIT,NOPE"`, true},
		{"flashinfer_loglevel", "0", false}, {"flashinfer_loglevel", "10", false}, {"flashinfer_loglevel", "11", true},
		{"sharded_checkpoint_min_tensor_parallel_size", "1", true}, {"sharded_checkpoint_min_tensor_parallel_size", "2", false},
		{"sharded_checkpoint_max_file_size_bytes", "5368709120", false}, {"sharded_checkpoint_max_file_size_bytes", "0", true},
		{"allowed_media_domains", `[]`, false}, {"allowed_media_domains", `["Media.Example.com"]`, false},
		{"allowed_media_domains", `["https://x.example"]`, true}, {"allowed_media_domains", `["169.254.169.254"]`, true}, {"allowed_media_domains", `["localhost"]`, true}, {"allowed_media_domains", `["db.internal"]`, true}, {"allowed_media_domains", `["*.example.com"]`, true}, {"allowed_media_domains", `null`, true},
		{"metrics_path", `"/x"`, true},
	} {
		problems := settingProblems(map[string]json.RawMessage{tc.key: json.RawMessage(tc.raw)})
		if (len(problems) > 0) != tc.bad {
			t.Fatal(tc.key, tc.raw, problems)
		}
	}
}
