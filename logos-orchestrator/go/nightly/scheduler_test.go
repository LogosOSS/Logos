package nightly

import (
	"context"
	"encoding/json"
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

func TestSchedulerFencesInterruptedJobsThenRestoresThroughTheSameWorker(t *testing.T) {
	testRestoreWorker(t, false)
}

func TestInterruptedP95RecheckRestartsMatchingLaneBeforeReleasingBudget(t *testing.T) {
	testRestoreWorker(t, true)
}

func testRestoreWorker(t *testing.T, interrupted bool) {
	t.Helper()
	db := isolatedDB(t)
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	t.Setenv("LOGOS_NIGHTLY_REQUEST_USERNAME", "")
	t.Setenv("LOGOS_WEBSERVICE_URL", "")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, e := db.Exec(`ALTER TABLE providers ADD name text,ADD api_key text; UPDATE providers SET name='Fixture',api_key='local-worker';
	CREATE TABLE maintenance_calibration(provider_id int);CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
	CREATE TABLE jobs(id int primary key,environment text,status text,request_payload jsonb,error_message text,updated_at timestamptz);
	CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb,created_at timestamptz default now(),delivered_at timestamptz);
	UPDATE nightly_benchmarks SET enabled=false,status='running',last_run_date='2026-04-04',last_run_window_revision=4,recovery='{"provider_id":28,"model":"demo","lane_id":"warm","model_scoped":true,"mutated":true,"gpu_budget":true,"lane_config":{"model":"demo","lane_id":"warm","vllm_config":{"max_num_seqs":8}},"vllm_config":{"max_num_seqs":8}}';
	INSERT INTO jobs VALUES(101,'model-provider-benchmark','running','{"nightly":true,"model_provider_id":39}',NULL,now()),(102,'model-provider-benchmark','running','{"nightly":false}',NULL,now());`)
	if e != nil {
		t.Fatal(e)
	}
	if interrupted {
		_, e = db.Exec(`CREATE TABLE model_provider_benchmarks(id int primary key,model_provider_id int,configuration jsonb);
    INSERT INTO model_provider_benchmarks VALUES(56,39,'{"nightly":{"p95_recheck":{"status":"started","repeat_baseline":{"job_id":101}}}}');
    UPDATE nightly_benchmarks SET recovery=recovery || '{"p95_recheck_in_flight":true,"p95_recheck_for":56,"trial_jobs":[101]}'::jsonb;`)
		if e != nil {
			t.Fatal(e)
		}
	}
	r := worker.NewRegistry(time.Hour)
	a := API{Registry: r, DB: db}
	if e := a.RestoreJournals(ctx); e != nil {
		t.Fatal(e)
	}
	wsAPI := worker.API{Registry: r, AllowInsecure: true, Identities: worker.Postgres{DB: db}}
	mux := http.NewServeMux()
	wsAPI.Routes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	resp, e := server.Client().Post(server.URL+"/logosdb/providers/logosnode/auth", "application/json", strings.NewReader(`{"shared_key":"local-worker","capabilities_models":["demo"]}`))
	if e != nil {
		t.Fatal(e)
	}
	var ticket struct {
		URL string `json:"ws_url"`
	}
	e = json.NewDecoder(resp.Body).Decode(&ticket)
	resp.Body.Close()
	if e != nil || ticket.URL == "" {
		t.Fatal(resp.StatusCode, e)
	}
	peer, _, e := websocket.Dial(ctx, ticket.URL, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer peer.CloseNow()
	var load, seq atomic.Int32
	load.Store(1)
	seq.Store(64)
	if interrupted {
		// A previous command may still be queued even when the lane already looks restored.
		seq.Store(8)
	}
	runtime := func() data {
		config := data{"model": "demo", "lane_id": "warm", "vllm_config": data{"max_num_seqs": seq.Load()}}
		lane := data{"lane_id": "warm", "model": "demo", "runtime_state": "loaded", "sleep_state": "awake", "lane_config": config, "active_requests": load.Load()}
		return data{"node_health": data{"healthy": true}, "lanes": []any{lane}}
	}
	if e = wsjson.Write(ctx, peer, data{"type": "hello", "worker_id": "Fixture", "actions": []string{"get_runtime", "get_lanes", "reconfigure_lane", "release_nightly_gpu_budget"}}); e != nil {
		t.Fatal(e)
	}
	if e = wsjson.Write(ctx, peer, data{"type": "status", "runtime": runtime()}); e != nil {
		t.Fatal(e)
	}
	for {
		s, e := r.Snapshot(28)
		if e == nil && s.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	var got []string
	var mutex sync.Mutex
	peerErr := make(chan error, 1)
	go func() {
		for {
			var cmd struct {
				Action, Type string
				ID           string `json:"cmd_id"`
				Params       data
			}
			if err := wsjson.Read(ctx, peer, &cmd); err != nil {
				return
			}
			if cmd.Type != "command" {
				continue
			}
			mutex.Lock()
			got = append(got, cmd.Action)
			mutex.Unlock()
			var out data
			switch cmd.Action {
			case "get_runtime", "get_lanes":
				out = runtime()
			case "reconfigure_lane":
				if sub(cmd.Params, "updates", "vllm_config", "max_num_seqs") != float64(8) || cmd.Params["nightly_gpu_budget"] != true || cmd.Params["force_restart"] != true {
					peerErr <- fmt.Errorf("unsafe mutation %v", cmd)
					return
				}
				seq.Store(8)
				out = data{"restarted": true, "lane_config": sub(obj(arr(runtime()["lanes"])[0]), "lane_config")}
			case "release_nightly_gpu_budget":
				if seq.Load() != 8 {
					peerErr <- fmt.Errorf("released unverified lane %v", cmd)
					return
				}
				out = data{}
			default:
				peerErr <- fmt.Errorf("unexpected command %v", cmd)
				return
			}
			if err := wsjson.Write(ctx, peer, data{"type": "command_result", "success": true, "cmd_id": cmd.ID, "result": out}); err != nil {
				return
			}
		}
	}()
	step := func() {
		t.Helper()
		if e := a.cycle(ctx, time.Now()); e != nil {
			t.Fatal(e)
		}
		select {
		case err := <-peerErr:
			t.Fatal(err)
		default:
		}
	}
	check := func(want bool, query string) {
		t.Helper()
		var b bool
		if e := db.QueryRow(query).Scan(&b); e != nil || b != want {
			t.Fatal(query, b, e)
		}
	}
	step()
	check(false, "SELECT request_payload ? 'recovery_fenced' FROM jobs WHERE id=101")
	if _, e = db.Exec("UPDATE jobs SET status='success' WHERE id=102"); e != nil {
		t.Fatal(e)
	}
	step()
	check(true, "SELECT status='running' AND request_payload ? 'recovery_fenced' FROM jobs WHERE id=101")
	check(true, "SELECT recovery IS NOT NULL FROM nightly_benchmarks")
	mutex.Lock()
	before := slices.Clone(got)
	mutex.Unlock()
	if !slices.Equal(before, []string{"get_runtime"}) {
		t.Fatal(before)
	}
	load.Store(0)
	step()
	check(true, "SELECT status='failed' AND error_message LIKE '%drained%' FROM jobs WHERE id=101")
	check(true, "SELECT status='success' AND NOT request_payload ? 'recovery_fenced' FROM jobs WHERE id=102")
	check(true, "SELECT recovery IS NULL AND status='interrupted_recovered' FROM nightly_benchmarks")
	step()
	check(true, "SELECT count(*)=1 FROM benchmark_completion_events")
	mutex.Lock()
	after := slices.Clone(got)
	mutex.Unlock()
	if !slices.Equal(after, []string{"get_runtime", "get_runtime", "get_lanes", "reconfigure_lane", "get_lanes", "release_nightly_gpu_budget"}) {
		t.Errorf("restoration and budget release order: %v", after)
	}
	if interrupted {
		check(true, "SELECT configuration#>>'{nightly,p95_recheck,status}'='partial' AND configuration#>>'{nightly,p95_recheck,repeat_baseline,job_id}'='101' FROM model_provider_benchmarks")
		check(true, "SELECT optimizer#>>'{nightly_session,p95_recheck_for}'='56' AND optimizer#>>'{nightly_session,trials_used}'='1' FROM nightly_benchmarks")
	}

}

func TestOutboxRetriesAndDeduplicatesAndProposalDisclosesOnlyPerformance(t *testing.T) {
	db := isolatedDB(t)
	if _, e := db.Exec(`CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb,created_at timestamptz default now(),delivered_at timestamptz);
	INSERT INTO benchmark_completion_events(event_id,payload) VALUES('nightly:test','{"model_provider_id":39,"status":"completed","provider_name":"Fixture"}')`); e != nil {
		t.Fatal(e)
	}
	var deliveries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body data
		if e := json.NewDecoder(r.Body).Decode(&body); e != nil || r.Header.Get("Authorization") != "Bearer test-secret" {
			w.WriteHeader(403)
			return
		}
		if r.URL.Path == "/internal/nightly-proposal" {
			if strings.Contains(fmt.Sprint(body), "private-file") || str(body["model"]) != "safe-test" || !strings.Contains(str(body["context"]), "max_num_seqs") {
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, `{"content":[{"type":"text","text":"{\"candidate_id\":1}"}]}`)
			return
		}
		if r.URL.Path != "/internal/notifications" || r.Header.Get("Idempotency-Key") != "nightly:test" || sub(body, "payload", "status") != "completed" {
			w.WriteHeader(400)
			return
		}
		if deliveries.Add(1) == 1 {
			w.WriteHeader(503)
		}
	}))
	defer server.Close()
	t.Setenv("LOGOS_WEBSERVICE_URL", server.URL)
	t.Setenv("LOGOS_INFERENCE_GATEWAY_URL", server.URL)
	a := API{DB: db, Secret: "test-secret"}
	for i := 0; i < 3; i++ {
		if e := a.deliver(t.Context()); e != nil {
			t.Fatal(e)
		}
	}
	if deliveries.Load() != 2 {
		t.Fatal(deliveries.Load())
	}
	opt := []data{{"max_num_seqs": 2}, {"max_num_seqs": 4, "command": "private-file"}}
	_, summary := proposalBody("safe-test", opt, []data{{"prompt": "private-file"}}, data{}, time.Minute)
	if strings.Contains(summary, "private-file") || a.cloudChoice(t.Context(), "safe-test", summary, 2) != 1 || choice(`{"candidate_id":2}`, 2) != -1 {
		t.Fatal(summary)
	}
}

func TestTemporaryWorkerHostBudgetAndPersistedCapacityDenial(t *testing.T) {
	rt := data{"host_memory": data{"source": "proc-meminfo", "available_mb": 6000}, "model_profiles": data{"demo": data{"disk_size_bytes": 1000 << 20}}, "lanes": []any{data{"model": "demo", "sleep_state": "sleeping", "host_ram_mb": 8000}, data{"model": "other", "host_ram_mb": 6000}}}
	if !temporaryFits(rt, "demo") {
		t.Fatal("counted an unrelated or sleeping lane")
	}
	rt["lanes"] = append(arr(rt["lanes"]), data{"model": "demo", "host_ram_mb": 2400})
	if temporaryFits(rt, "demo") {
		t.Fatal("ignored observed awake PSS")
	}
	rt["host_memory"] = data{"source": "unavailable"}
	if !temporaryFits(rt, "demo") {
		t.Fatal("old workers cannot report host memory")
	}
	db := isolatedDB(t)
	if _, e := db.Exec(`CREATE TABLE jobs (id int primary key,environment text,status text,error_message text,result_payload jsonb);
	INSERT INTO jobs VALUES(1,'model-provider-benchmark','failed','not enough memory','{"failure":{"reason_code":"nightly_gpu_budget"}}')`); e != nil {
		t.Fatal(e)
	}
	x := execution{api: &API{DB: db}}
	_, e := x.jobResult(t.Context(), 1)
	if r, ok := e.(refused); !ok || r.reason != "nightly_gpu_budget" {
		t.Fatal(e)
	}
}
