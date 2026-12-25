package nightly

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/worker"
)

func recheckLane(seqs int) data {
	config := data{"lane_id": "warm", "model": "demo", "vllm": true, "vllm_config": data{"max_num_seqs": seqs}}
	return data{"lane_id": "warm", "model": "demo", "occupied_gpu_devices": "0", "runtime_state": "loaded", "sleep_state": "awake", "active_requests": 0, "lane_config": config}
}

func recheckWorker(t *testing.T, ctx context.Context, registry *worker.Registry, seqs *atomic.Int32, wantAtRelease int32, siblings ...data) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = registry.Serve(ctx, conn, worker.Admission{Provider: 28, Worker: "fixture"})
		}
	}))
	t.Cleanup(server.Close)
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.CloseNow() })
	runtime := func() data {
		gpu := data{"kind": "nvidia", "name": "fixture", "memory_total_mb": 16000}
		lanes := []data{recheckLane(int(seqs.Load()))}
		if len(siblings) > 0 {
			lanes[0]["is_static"] = true
		}
		return data{"supports_nightly_gpu_budget": true, "lanes": append(lanes, siblings...), "node_health": data{"healthy": true}, "devices": data{"nvidia_smi_available": true, "devices": []any{gpu}}}
	}
	hello := data{"type": "hello", "configured_models": []string{"demo"}, "actions": []string{"get_runtime", "get_lanes", "reconfigure_lane", "check_nightly_gpu_budget", "release_nightly_gpu_budget"}}
	if err = wsjson.Write(ctx, peer, hello); err != nil {
		t.Fatal(err)
	}
	if err = wsjson.Write(ctx, peer, data{"type": "status", "runtime": runtime()}); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			var cmd struct {
				Type, Action string
				ID           string `json:"cmd_id"`
				Params       data
			}
			if wsjson.Read(ctx, peer, &cmd) != nil {
				return
			}
			if cmd.Type != "command" {
				continue
			}
			out := runtime()
			switch cmd.Action {
			case "get_runtime", "get_lanes":
			case "reconfigure_lane":
				next := int32(numeric(sub(cmd.Params, "updates", "vllm_config", "max_num_seqs")))
				if cmd.Params["nightly_gpu_budget"] != true || cmd.Params["lane_id"] != "warm" || (next != 16 && next != 20) {
					t.Errorf("unexpected mutation %v", cmd)
					return
				}
				seqs.Store(next)
				if wsjson.Write(ctx, peer, data{"type": "status", "runtime": runtime()}) != nil {
					return
				}
				out = data{"restarted": true, "lane_config": recheckLane(int(next))["lane_config"]}
			case "check_nightly_gpu_budget":
				if cmd.Params["lane_id"] != "warm" {
					t.Error("unexpected budget lane", cmd.Params)
				}
				out = data{"ok": true, "required_mib_by_gpu": data{"0": 2048}}
			case "release_nightly_gpu_budget":
				if got := seqs.Load(); got != wantAtRelease {
					t.Errorf("released with %d sequences, want %d", got, wantAtRelease)
				}
				seqs.Store(0)
				out = data{}
			default:
				t.Errorf("unexpected action %s", cmd.Action)
				return
			}
			if wsjson.Write(ctx, peer, data{"type": "command_result", "success": true, "cmd_id": cmd.ID, "result": out}) != nil {
				return
			}
		}
	}()
	for {
		if s, err := registry.Snapshot(28); err == nil && s.HasStatus {
			return s.ID
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func TestP95ReplayOnReservedWorkerCompletesBothArmsAndRestores(t *testing.T) {
	db := isolatedDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	zone := "UTC"
	if time.Now().UTC().Hour() >= 22 {
		zone = "Etc/GMT+12"
	}
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", zone)
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	_, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture', ADD base_url text, ADD api_key text;
        ALTER TABLE model_provider ADD endpoint text,ADD api_key text;
        CREATE TABLE maintenance_calibration(provider_id int);
        CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
        CREATE TABLE lane_locks(provider_id int,lane_id text,locked bool);
        CREATE TABLE jobs(id serial primary key,status text,environment text,request_payload jsonb,result_payload jsonb,error_message text,created_at timestamptz default now(),updated_at timestamptz default now());
        CREATE TABLE model_provider_benchmarks(id int primary key,model_provider_id int,configuration jsonb);
        INSERT INTO model_provider_benchmarks VALUES(2,39,'{"nightly":{}}');
        UPDATE maintenance_window SET window_start='00:00',window_end='23:59';
        UPDATE nightly_benchmarks SET enabled=true,recovery='{}',status='running',last_run_window_revision=window_revision`)
	if err != nil {
		t.Fatal(err)
	}
	r := worker.NewRegistry(time.Hour)
	r.ColdGuards = calibrationGuard(true)
	a := API{Registry: r, DB: db, Secret: "fixture"}
	var seqs atomic.Int32
	seqs.Store(20)
	session := recheckWorker(t, ctx, r, &seqs, 16)
	var mu sync.Mutex
	var measurements []int32
	meta := replayWorkload(t, ctx, &a, func() {
		mu.Lock()
		measurements = append(measurements, seqs.Load())
		mu.Unlock()
	})
	check := p95Recheck{
		search:   data{"worker_session": session, "recheck_devices": "0", "workload_id": meta.ID, "series_key": "series"},
		original: p95Run(1, 500, 1000, 16), candidate: p95Run(2, 450, 1040, 20),
		baseline: baselineSettings(nil, &meta), params: data{"max_num_seqs": 20}, seconds: 3,
	}
	for _, m := range []measurement{check.original, check.candidate} {
		m.Configuration["workload"] = data{"id": meta.ID}
		m.Configuration["serving"] = worker.PublicServingSettings(recheckLane(int(numeric(sub(m.Configuration, "serving", "max_num_seqs")))))
	}
	held, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
		locked, err := a.withPair(ctx, 39, func(lock *sql.Conn) error {
			j := data{"provider_id": 28, "model": "demo", "model_scoped": true, "lane_id": "warm", "mutated": true, "gpu_budget": true, "lane_config": recheckLane(16)["lane_config"], "vllm_config": data{"max_num_seqs": 16}, "trial_jobs": []any{90}}
			x := execution{api: &a, cluster: cluster, lock: lock, pair: 39, target: target{Pair: 39, Provider: 28, Model: 7, Name: "demo"}, journal: j}
			if e := x.reserve(ctx); e != nil {
				return e
			}
			done, e := x.recheckP95(ctx, check, 3)
			if e != nil {
				return e
			}
			if !done || j["adoption"] != nil || j["p95_recheck_in_flight"] != nil || len(arr(j["trial_jobs"])) != 3 {
				var details string
				_ = db.QueryRow("SELECT coalesce(string_agg(coalesce(error_message,status),','),'none') FROM jobs").Scan(&details)
				return fmt.Errorf("incomplete replay, jobs %s, journal %v", details, j)
			}
			return x.finish(ctx, "completed", nil)
		})
		if err == nil && !locked {
			return fmt.Errorf("missing pair lock")
		}
		return err
	})
	if !held || err != nil {
		t.Fatal(held, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(measurements, []int32{16, 20}) || seqs.Load() != 0 {
		t.Fatal(measurements, seqs.Load())
	}
	var verified bool
	err = db.QueryRow(`SELECT (SELECT count(*)=2 FROM jobs WHERE status='success' AND NOT result_payload ? 'benchmark_id')
        AND (SELECT count(*)=1 FROM model_provider_benchmarks)
        AND configuration#>>'{nightly,p95_recheck,status}'='completed'
        AND configuration#>>'{nightly,p95_recheck,repeat_baseline,job_id}'='1'
        AND configuration#>>'{nightly,p95_recheck,repeat_candidate,job_id}'='2'
        FROM model_provider_benchmarks WHERE id=2`).Scan(&verified)
	if err != nil || !verified {
		t.Fatal("diagnostics not attached exclusively to original trial", err)
	}
}

// All measurement requests must stay pinned to the reserved job, including
// failed baselines. Only measured requests count towards the observed order.
func replayWorkload(t *testing.T, ctx context.Context, a *API, onMeasurement func()) snapshot {
	t.Helper()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id := a.Registry.BenchmarkTrial(28, "demo")
		if _, ok := signedProvider(a.Secret, req, id, "demo"); !ok {
			t.Error("measurement escaped its pinned job")
			w.WriteHeader(403)
			return
		}
		if req.Header.Get(phaseHeader) == "warmup" {
			fmt.Fprint(w, `{"choices":[]}`)
			return
		}
		if onMeasurement != nil {
			onMeasurement()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(gateway.Close)
	t.Setenv("LOGOS_BENCHMARK_INTERNAL_BASE_URL", gateway.URL)
	meta, err := a.save(ctx, snapshot{Model: 7, ModelName: "demo", Name: "fixture", Provenance: "synthetic"}, []data{{"source_log_id": -1, "body": data{"messages": []any{data{"role": "user", "content": "ok"}}, "max_tokens": 8}}})
	if err != nil {
		t.Fatal(err)
	}
	return meta
}
