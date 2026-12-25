package nightly

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManualPostgresAdmissionCompletionCancellationAndSpend(t *testing.T) {
	db := isolatedDB(t)
	_, e := db.Exec(`ALTER TABLE providers ADD COLUMN name text,ADD COLUMN base_url text,ADD COLUMN api_key text;ALTER TABLE model_provider ADD COLUMN endpoint text,ADD COLUMN api_key text;
 CREATE TABLE maintenance_calibration(provider_id int);CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
 CREATE TABLE jobs(id serial primary key,status text,environment text,request_payload jsonb,result_payload jsonb,error_message text,created_at timestamptz default now(),updated_at timestamptz default now());
 CREATE TABLE model_provider_benchmarks(id serial primary key,model_provider_id int,configuration jsonb,dataset text,sample_size int,metrics jsonb,recorded_at timestamptz);
 UPDATE providers SET name='local test',provider_type='cloud',api_key='provider-fixture-credential'`)
	if e != nil {
		t.Fatal(e)
	}
	var charged, denied atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/provider-spend/status" || r.URL.Query().Get("provider_id") != "28" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong spend check")
		}
		if denied.Load() > 0 {
			w.WriteHeader(402)
		} else {
			w.WriteHeader(204)
		}
	}))
	defer gateway.Close()
	t.Setenv("LOGOS_INFERENCE_GATEWAY_URL", gateway.URL)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer provider-fixture-credential" || r.Header.Get(phaseHeader) != "warmup" {
			t.Error("wrong warmup")
		}
		charged.Add(1)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"OK"}}]}`)
	}))
	defer origin.Close()
	if _, e := db.Exec("UPDATE providers SET base_url=$1", origin.URL); e != nil {
		t.Fatal(e)
	}
	a := &API{DB: db, Secret: "test", DatasetClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		raw := `{"splits":[{"config":"main","split":"test"}]}`
		if r.URL.Path == "/first-rows" {
			raw = `{"features":[{"name":"question","type":{"dtype":"string"}}],"rows":[]}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}}
	mux := http.NewServeMux()
	a.Routes(mux)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	program := filepath.Join(bin, "guidellm")
	script := "#!/bin/sh\nset -eu\n[ \"$1\" = run ]\n[ \"$2\" = --config ]\n" + `cat > "${3%/*}/benchmarks.json" <<'REPORT'
{"metadata":{"helper":"local","api_key":"provider-fixture-credential"},"benchmarks":[{"config":{},"metrics":{"request_totals":{"total":1,"successful":1,"errored":0,"incomplete":0}}}]}
REPORT
`
	if e = os.WriteFile(program, []byte(script), 0700); e != nil {
		t.Fatal(e)
	}
	settings := runRequest{runSettings: initialRun(), Pair: 39}
	settings.Samples = 1
	denied.Store(1)
	_, _, e = a.submitBenchmark(t.Context(), settings, "", nil, nil)
	if f, ok := e.(maintenanceError); !ok || f.code != 402 || charged.Load() != 0 {
		t.Fatal("unapproved spend", e, charged.Load())
	}
	denied.Store(0)
	for _, tc := range []struct{ kind, endpoint, problem string }{
		{"cloud", "http://example.invalid", "credentials require HTTPS"},
		{"cloud", "https://example.invalid/?q=1", "no valid endpoint"},
		{"logosnode", "", "lane preparation is unavailable"},
	} {
		if _, err := db.Exec("UPDATE providers SET base_url=$1,provider_type=$2", tc.endpoint, tc.kind); err != nil {
			t.Fatal(err)
		}
		if id, _, err := a.submitBenchmark(t.Context(), settings, "", nil, nil); err == nil || !strings.Contains(err.Error(), tc.problem) || id != 0 || charged.Load() != 0 {
			t.Fatal(tc, id, err, charged.Load())
		}
	}
	if _, err := db.Exec("UPDATE providers SET base_url=$1,provider_type='cloud'", origin.URL); err != nil {
		t.Fatal(err)
	}
	id, done, e := a.submitBenchmark(t.Context(), settings, "", nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	wait := func(done <-chan struct{}) {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("job stuck")
		}
	}
	wait(done)
	var status, result string
	var claim, measured int
	if e = db.QueryRow("SELECT status,coalesce(error_message,'') FROM jobs WHERE id=$1", id).Scan(&status, &result); e != nil || status != "success" {
		t.Fatal(status, result, e)
	}
	if e = db.QueryRow("SELECT count(*),coalesce(max(configuration::text),'') FROM model_provider_benchmarks").Scan(&measured, &result); e != nil || measured != 1 || strings.Contains(result, "provider-fixture-credential") {
		t.Fatal("persisted invalid measurement", result, e)
	}
	if e = db.QueryRow("SELECT count(*) FROM maintenance_benchmark").Scan(&claim); e != nil || claim != 0 {
		t.Fatal("completed slot retained", claim, e)
	}
	if e = os.WriteFile(program, []byte("#!/bin/sh\nsleep 120 & wait\n"), 0700); e != nil {
		t.Fatal(e)
	}
	id, done, e = a.submitBenchmark(t.Context(), settings, "", nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	if _, _, e = a.submitBenchmark(t.Context(), settings, "", nil, nil); e == nil {
		t.Fatal("duplicate provider admission")
	}
	r := httptest.NewRequest("POST", fmt.Sprintf("/internal/model_benchmarks/jobs/%d/cancel", id), nil)
	r.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	wait(done)
	if e = db.QueryRow("SELECT status,error_message FROM jobs WHERE id=$1", id).Scan(&status, &result); e != nil || status != "failed" || result != "Benchmark cancelled by administrator" {
		t.Fatal(e, status, result)
	}
	if e = db.QueryRow("SELECT count(*) FROM maintenance_benchmark").Scan(&claim); e != nil || claim != 0 {
		t.Fatal("cancelled slot retained", claim, e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if e := a.Shutdown(ctx); e != nil {
		t.Fatal(e)
	}
}
