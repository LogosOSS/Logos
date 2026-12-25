package nightly

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestQuotaRetainsWorkerBlocksAndOffersParallelWorkers(t *testing.T) {
	day := "2026-10-21"
	rs := []schedule{{pair: 1, provider: 7}, {pair: 2, provider: 7}, {pair: 3, provider: 8}}
	cs := []placement{{1, 7}, {2, 7}, {3, 8}}
	b := workerBlocks(rs, cs, day, 2, 2)
	if len(b) != 2 || !slices.Equal(b[0].members, []int64{1}) || !slices.Equal(b[1].members, []int64{3}) {
		t.Fatal(b)
	}
	rs[0].day = day
	rs[0].optimizer = data{"nightly_session": data{"date": day, "worker_id": 7, "worker_plan": []any{json.Number("2"), json.Number("1")}}}
	b = workerBlocks(rs, cs, day, 1, 1)
	if len(b) != 1 || !slices.Equal(b[0].members, []int64{2, 1}) {
		t.Fatal(b)
	}
	rs[0].state = capacityWaiting
	rs[0].enabled = true
	rs[0].updated = time.Now()
	if rs[0].claimable(time.Now(), day) || !rs[0].claimable(time.Now().Add(time.Minute), day) {
		t.Fatal("capacity retry window")
	}
}
func TestLiveReplicasSeparateCapacityFromComparableSettings(t *testing.T) {
	now := time.Now()
	runtime := data{"timestamp": now.Format(time.RFC3339Nano)}
	makeLane := func(id, dt string) data {
		return data{"lane_id": id, "model": "demo", "runtime_state": "loaded", "sleep_state": "awake", "lane_config": data{"vllm": true, "vllm_config": data{"kv_cache_dtype": "auto"}}, "backend_metrics": data{"resolved_kv_cache_dtype": dt}}
	}
	runtime["lanes"] = []any{makeLane("a", "fp8"), makeLane("b", "fp8")}
	got := deployment(runtime, true, true, false, false, nil, "demo", "series", now)
	if got["status"] != "active" || got["series_key"] != "series" || got["resolved_kv_cache_dtype"] != "fp8" {
		t.Fatal(got)
	}
	runtime["lanes"] = []any{makeLane("a", "fp8"), makeLane("b", "float16")}
	got = deployment(runtime, true, true, false, false, nil, "demo", "series", now)
	if got["series_key"] != nil || got["mixed_configuration"] != true || len(obj(got["configuration"])) != 0 || got["available"] != true {
		t.Fatal(got)
	}
	for _, test := range []struct {
		online, failed, first bool
		now                   time.Time
		want                  string
	}{{false, false, false, now, "offline"}, {true, true, true, now, "unreachable"}, {true, false, false, now, "waiting"}, {true, false, true, now.Add(time.Hour), "stale"}} {
		d := deployment(runtime, test.first, test.online, test.failed, true, nil, "demo", "series", test.now)
		if d["status"] != test.want || len(d["replicas"].([]data)) > 0 {
			t.Fatal(d)
		}
	}
	runtime["lanes"] = []any{}
	runtime["configured_vllm_by_model"] = data{"demo": data{"max_num_seqs": 8}}
	got = deployment(runtime, true, true, false, false, nil, "demo", "series", now)
	if got["status"] != "configured" || obj(got["configured_settings"])["max_num_seqs"] != 8 || got["series_key"] != nil {
		t.Fatal(got)
	}
}

func TestReplicaReportsOccupancyOutsideServingSettings(t *testing.T) {
	now := time.Now()
	replica := func(id string, occupied any) data {
		return data{
			"lane_id": id, "model": "demo", "runtime_state": "loaded", "occupied_gpu_devices": occupied,
			"effective_gpu_devices": "all",
			"lane_config":           data{"vllm": true, "vllm_config": data{"max_num_seqs": 8}},
		}
	}
	runtime := data{
		"timestamp": now.Format(time.RFC3339Nano),
		"lanes":     []any{replica("a", " 1,2 "), replica("b", "  "), replica("c", 3)},
	}
	got := deployment(runtime, true, true, false, false, nil, "demo", "series", now)
	rows := got["replicas"].([]data)
	if len(rows) != 3 || rows[0]["occupied_gpu_devices"] != "1,2" {
		t.Fatalf("unexpected replica occupancy: %v", rows)
	}
	for _, row := range rows[1:] {
		if _, ok := row["occupied_gpu_devices"]; ok {
			t.Errorf("unknown occupancy published: %v", row)
		}
	}
	if got["mixed_configuration"] != false || got["series_key"] != "series" {
		t.Fatal("occupancy changed how replicas are compared")
	}
	for _, row := range rows {
		if !reflect.DeepEqual(row["configuration"], data{"max_num_seqs": 8}) {
			t.Errorf("unexpected serving settings: %v", row)
		}
	}
}

func TestWorkerModelSelectionCannotDisplaceOverlappingReplica(t *testing.T) {
	l := func(id, model, gpu string, static bool) data {
		return data{"lane_id": id, "model": model, "runtime_state": "loaded", "is_static": static, "lane_config": data{"gpu_devices": gpu, "vllm": true}}
	}
	runtime := data{"lanes": []any{l("a", "demo", "0", true), l("x", "other", "0", false), l("c", "demo", "1", true), l("b", "demo", "2", false)}}
	if selectedLane(runtime, "demo", nil)["lane_id"] != "c" || selectedLane(runtime, "demo", map[string]bool{"c": true})["lane_id"] != "b" {
		t.Fatal(runtime)
	}
}
func TestStatusAndOverviewUsePersistedRowsWhileWorkerOffline(t *testing.T) {
	db := isolatedDB(t)
	_, e := db.Exec(`ALTER TABLE providers ADD name text;UPDATE providers SET name='Fixture';CREATE TABLE jobs(id int,environment text,status text,request_payload jsonb);CREATE TABLE model_provider_benchmarks(id int,model_provider_id int,metrics jsonb,configuration jsonb,sample_size int,recorded_at timestamptz);`)
	if e != nil {
		t.Fatal(e)
	}
	a := API{DB: db, Secret: "fixture"}
	m := http.NewServeMux()
	a.Routes(m)
	got := post(m, "status", "fixture", `{"model_provider_id":39,"refresh_deployment":true}`)
	if got.Code != 200 {
		t.Fatal(got.Code, got.Body.String())
	}
	var row data
	decode(got.Body.Bytes(), &row)
	if sub(row, "deployment", "status") != "offline" || row["worker_ready"] != false || sub(row, "selection", "best_observed") != nil || len(arr(row["plan"])) != 1 {
		t.Fatal(row)
	}
	if sub(arr(row["plan"])[0], "concurrency") != json.Number("4") {
		t.Fatal(row["plan"])
	}
	if _, e = db.Exec("UPDATE nightly_benchmarks SET enabled=true,last_run_date=NULL"); e != nil {
		t.Fatal(e)
	}
	got = post(m, "overview", "fixture", "{}")
	if got.Code != 200 {
		t.Fatal(got.Code, got.Body.String())
	}
	decode(got.Body.Bytes(), &row)
	if sub(arr(row["schedules"])[0], "state") != "blocked" {
		t.Fatal(row)
	}
	rr := httptest.NewRecorder()
	a.status(rr, httptest.NewRequest("POST", base+"status", nil))
	if rr.Code != 422 {
		t.Fatal(rr.Code)
	}
	target, e := a.target(context.Background(), 39)
	if e != nil {
		t.Fatal(e)
	}
	c, e := a.temporaryLane(context.Background(), target, data{"lanes": []any{data{"lane_id": "nightly-39", "model": "demo", "lane_config": data{"vllm": true, "gpu_devices": "0", "vllm_config": data{"kv_cache_dtype": "auto"}}}}})
	if e != nil || c["lane_id"] != "nightly-39-temp" || c["gpu_devices"] != "" || !reflect.DeepEqual(c["vllm_config"], data{"kv_cache_dtype": "auto"}) {
		t.Fatal(c, e)
	}
}
