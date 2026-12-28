package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

type insightsFixture struct{ laneOpsFixture }

func (*insightsFixture) insights(context.Context, int64, []string) (insightData, error) {
	two := 2
	return insightData{sources: map[string]string{}, catalog: map[string]int64{"largest": 17}, profiles: map[string]insightProfile{"largest": {slice: &two, values: map[string]any{"residency_source": "calibrated", "tensor_parallel_size": float64(2), "max_context_length": float64(8192), "min_context_fraction": .25, "min_kv_cache_mb": float64(1024), "max_kv_cache_mb": float64(2048), "kv_cache_to_max_model_len_pairs": []any{map[string]any{"kv_mb": float64(2048), "max_model_len": float64(8192)}}, "calibrations_by_tp": []any{map[string]any{"tp": float64(4)}, map[string]any{"tp": float64(2)}}}}}}, nil
}
func opCall(m *http.ServeMux, path, body string) *httptest.ResponseRecorder {
	q := httptest.NewRequest("POST", "/internal/logosnode/"+path, strings.NewReader(body))
	q.Header.Set("Authorization", "Bearer ops")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, q)
	return w
}
func TestNodeConfigInsightsRecordsCalibratedPlacementOnOfflineNode(t *testing.T) {
	m := http.NewServeMux()
	o := Operations{Registry: NewRegistry(time.Minute), Store: &insightsFixture{}, Secret: "ops", BenchmarkInsights: func(context.Context, int64, map[string]map[string]any) (map[string]map[string]any, error) {
		return map[string]map[string]any{"largest": {"best_observed": 1}}, nil
	}}
	o.Routes(m)
	w := opCall(m, "node_config/insights", `{"provider_id":7,"lane_model":"largest"}`)
	var response struct {
		Worker struct{ Online bool }
		Models []struct {
			Model       string `json:"model_name"`
			ID          int    `json:"model_id"`
			Floor       int    `json:"min_context_tokens"`
			Expected    map[string]any
			Calibration struct {
				Status  string
				Results []map[string]any
			}
			Benchmark map[string]any
		}
	}
	if e := json.Unmarshal(w.Body.Bytes(), &response); e != nil || w.Code != 200 || response.Worker.Online || len(response.Models) != 1 {
		t.Fatal(w.Code, w.Body.String(), e)
	}
	model := response.Models[0]
	if model.Model != "largest" || model.ID != 17 || model.Floor != 2048 || model.Expected["kv_cache_memory_bytes"] != "2048M" || model.Calibration.Status != "calibrated" || len(model.Calibration.Results) != 1 || model.Calibration.Results[0]["active"] != true || model.Benchmark["best_observed"] != float64(1) {
		t.Fatal(model)
	}
}
func TestPublicServingUsesRuntimeEvidenceAndStripsNestedSecrets(t *testing.T) {
	cfg := map[string]any{"gpu_devices": "1", "vllm_config": map[string]any{"kv_cache_memory_bytes": "1G", "kv_cache_dtype": "auto", "extra_args": []any{"-pp", "2", "--hf-overrides", `{"token":"private","pos":3}`}}}
	m := PublicServingSettings(map[string]any{"lane_config": cfg, "launch_settings": map[string]any{"kv_cache_dtype": "unrecognized", "speculative_config": `{"private":"secret"}`}, "backend_metrics": map[string]any{"pipeline_parallel_size": float64(3)}})
	if m["gpu_devices"] != "1" || m["kv_cache_memory"] != "1G" || m["kv_cache_dtype"] != nil || m["pipeline_parallel_size"] != float64(3) || m["speculative_config"] != "custom" || m["hf_overrides"].(map[string]any)["token"] != nil || m["hf_overrides"].(map[string]any)["pos"] != float64(3) {
		t.Fatal(m)
	}
	for spec, want := range map[string]string{"1.5g": "1500000000", "1G": "1073741824", "513": "513"} {
		v := insightCache(spec)
		if v != json.Number(want) {
			t.Fatal(spec, v)
		}
	}
	for _, invalid := range []string{"1.5G", "0", "2GiB"} {
		if insightCache(invalid) != nil {
			t.Fatal(invalid)
		}
	}
}
func TestOperatorLoadAdmitsOneRequestAndReportsConfirmedResult(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	m := http.NewServeMux()
	o := Operations{Registry: r, Store: &insightsFixture{}, Secret: "ops"}
	o.Routes(m)
	for ctx.Err() == nil {
		if snap, e := r.Snapshot(7); e == nil && snap.HasStatus {
			break
		}
		time.Sleep(time.Millisecond)
	}
	path := "lanes/add"
	body := `{"provider_id":7,"lane":{"model":"org/model","kv_cache_mib":1024}}`
	if w := opCall(m, path, `{"provider_id":7,"lane":{"model":"org/model","kv_cache_mib":false}}`); w.Code != 422 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := opCall(m, path, `{"provider_id":7,"lane":{"model":"org/model","kv_cache_mib":3}}`); w.Code != 422 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := opCall(m, path, body); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := opCall(m, path, body); w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	var command struct {
		Action string
		ID     string `json:"cmd_id"`
		Params map[string]any
	}
	if e := wsjson.Read(ctx, peer, &command); e != nil || command.Action != "add_lane" {
		t.Fatal(command, e)
	}
	if c := command.Params["vllm_config"].(map[string]any); c["max_model_len"] != float64(8192) || c["kv_cache_memory_bytes"] != "1G" {
		t.Fatal(c)
	}
	if e := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "success": true, "cmd_id": command.ID}); e != nil {
		t.Fatal(e)
	}
	status := func() string {
		return opCall(m, "lanes/load_status", `{"provider_id":7,"model":"org/model"}`).Body.String()
	}
	if s := status(); !strings.Contains(s, `"status":"running"`) {
		t.Fatal(s)
	}
	f := coldFixture()
	f["lanes"] = []any{map[string]any{"lane_id": command.Params["lane_id"], "model": "org/model", "runtime_state": "loaded"}}
	if e := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": f}); e != nil {
		t.Fatal(e)
	}
	for ctx.Err() == nil {
		if strings.Contains(status(), `"status":"succeeded"`) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal(status())
}

func TestInsightsReportThePlatformOfTheWorker(t *testing.T) {
	for devices, want := range map[string]any{`{"mode":"metal"}`: "metal", `{"mode":"nvidia","devices":[]}`: "nvidia", `{}`: nil, ``: nil, `{"mode":""}`: nil} {
		rt := map[string]json.RawMessage{}
		if devices != "" {
			rt["devices"] = json.RawMessage(devices)
		}
		if got := deviceModeOf(rt); got != want {
			t.Fatal(devices, got, want)
		}
	}
}
