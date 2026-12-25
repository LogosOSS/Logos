package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/inferencejobs"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/worker"
)

type localJobFixture struct {
	routingFixture
	ctx     context.Context
	mux     *http.ServeMux
	workers *worker.Registry
	runner  *inferencejobs.API
}

func newLocalJobFixture(t *testing.T) localJobFixture {
	t.Helper()
	f := newRoutingFixture(t)
	// The job runner must only claim rows submitted by this test.
	f.db.SetMaxOpenConns(1)
	f.exec("CREATE TEMP TABLE jobs (LIKE public.jobs INCLUDING DEFAULTS)")
	keys := identity.Postgres{DB: f.db}
	api := API{
		Auth: &identity.Public{Store: keys}, DB: f.db, Candidates: f.candidates,
		Workers: worker.NewRegistry(time.Minute), Live: &monitoring.Live{},
		Timeout: 5 * time.Second, QueueTimeout: 8 * time.Second,
	}
	jobs := inferencejobs.New(f.db, api.Auth, keys, api.JobTarget, api.ServeJob, nil, nil)
	mux := http.NewServeMux()
	api.Routes(mux)
	jobs.Routes(mux)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(cancel)
	return localJobFixture{routingFixture: f, ctx: ctx, mux: mux, workers: api.Workers, runner: jobs}
}

func (f localJobFixture) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.runner.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (f localJobFixture) call(method, path string, headers http.Header) *httptest.ResponseRecorder {
	var body string
	if method == "POST" {
		body = fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"question"}]}`, f.name)
	}
	r := httptest.NewRequestWithContext(f.ctx, method, path, strings.NewReader(body))
	if headers != nil {
		r.Header = headers.Clone()
	}
	r.Header.Set("Authorization", "Bearer "+f.name)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func (f localJobFixture) submit(t *testing.T, headers http.Header) string {
	t.Helper()
	w := f.call("POST", "/jobs/v1/chat/completions", headers)
	if w.Code != http.StatusAccepted || !strings.HasPrefix(w.Header().Get("Location"), "/jobs/") {
		t.Fatal("job submission", w.Code, w.Body)
	}
	return w.Header().Get("Location")
}

func (f localJobFixture) poll(t *testing.T, path, want string) *httptest.ResponseRecorder {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		w := f.call("GET", path, nil)
		var row struct{ Status string }
		if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil {
			t.Fatal("job status", w.Code, w.Body, err)
		}
		if row.Status == want {
			if want != "running" {
				return w
			}
			// The runner claims the job before resolving deployments. Wait until
			// routing actually needs this model before attaching its worker.
			demand := f.workers.DemandSnapshot()
			if len(demand) == 1 && demand[0].Model == f.name && demand[0].Count == 1 {
				return w
			}
		}
		if row.Status != "pending" && row.Status != "running" {
			t.Fatalf("expected job state %s, got HTTP %d: %s", want, w.Code, w.Body)
		}
		select {
		case <-f.ctx.Done():
			t.Fatalf("waiting for %s: %v, last poll: %s", want, f.ctx.Err(), w.Body)
		case <-tick.C:
		}
	}
}

func (f localJobFixture) reply(t *testing.T, peer *websocket.Conn, tokens int) {
	t.Helper()
	var cmd struct {
		ID     string `json:"cmd_id"`
		Action string
		Params struct {
			Payload struct {
				Model  string
				Stream bool
			}
		}
	}
	if err := wsjson.Read(f.ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Action != "infer" || cmd.ID == "" || cmd.Params.Payload.Model != f.name || cmd.Params.Payload.Stream {
		t.Fatalf("unexpected worker command %+v", cmd)
	}
	result := fmt.Sprintf(`{"status_code":200,"body":{"choices":[{"message":{"role":"assistant","content":"ready"}}],"usage":{"prompt_tokens":5,"completion_tokens":%d,"total_tokens":%d}}}`, tokens-5, tokens)
	if err := wsjson.Write(f.ctx, peer, worker.Frame{Type: "command_result", ID: cmd.ID, Success: true, Result: json.RawMessage(result)}); err != nil {
		t.Fatal(err)
	}
}

func TestQueuedJobWaitsForLocalWorker(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	f := newLocalJobFixture(t)
	f.start(t)
	path := f.submit(t, nil)
	if w := f.poll(t, path, "running"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	peer := streamWorker(t, f.ctx, f.workers, f.routingFixture)
	f.reply(t, peer, 10)
	w := f.poll(t, path, "success")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ready"`) {
		t.Fatal("job did not recover when the worker connected", w.Code, w.Body)
	}
}

func TestHTTPAndQueuedJobShareLocalLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rpm, tpm int
		settings string
		jobFirst bool
		tokens   int
		reason   string
	}{
		{"team RPM", 1, 10, `{}`, true, 9, "RPM limit reached (1/60s)"},
		{"team TPM", 2, 10, `{}`, false, 10, "TPM limit reached (10/60s)"},
		{"key RPM", 20, 200, `{"rpm_limit":1,"tpm_limit":10}`, false, 9, "RPM limit reached (1/60s)"},
		{"key TPM", 20, 200, `{"rpm_limit":2,"tpm_limit":10}`, true, 10, "TPM limit reached (10/60s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocalJobFixture(t)
			f.start(t)
			f.exec("UPDATE teams SET default_local_rpm_limit=$2,default_local_tpm_limit=$3 WHERE id=$1", *f.key.Team, tc.rpm, tc.tpm)
			f.exec("UPDATE api_keys SET settings=$2::jsonb WHERE id=$1", f.key.ID, tc.settings)
			peer := streamWorker(t, f.ctx, f.workers, f.routingFixture)
			const direct = "/v1/chat/completions"
			var first, denied *httptest.ResponseRecorder
			if tc.jobFirst {
				path := f.submit(t, nil)
				f.reply(t, peer, tc.tokens)
				first = f.poll(t, path, "success")
				denied = f.call("POST", direct, nil)
			} else {
				response := make(chan *httptest.ResponseRecorder, 1)
				go func() { response <- f.call("POST", direct, nil) }()
				f.reply(t, peer, tc.tokens)
				first = <-response
				denied = f.poll(t, f.submit(t, nil), "success")
			}
			if first.Code != 200 || !strings.Contains(first.Body.String(), `"ready"`) {
				t.Fatal("first request", first.Code, first.Body)
			}
			if denied.Code != 429 || !strings.Contains(denied.Body.String(), tc.reason) {
				t.Fatal("expected shared limit", tc.reason, denied.Code, denied.Body)
			}
			var admitted, rejected int
			err := f.db.QueryRowContext(f.ctx, `SELECT
       count(*) FILTER (WHERE rate_limit_admitted AND timestamp_provider_call IS NOT NULL AND result_status='success'),
       count(*) FILTER (WHERE NOT rate_limit_admitted AND timestamp_provider_call IS NULL AND result_status='error')
    FROM log_entry WHERE api_key_id=$1 AND provider_id=$2`, f.key.ID, f.provider).Scan(&admitted, &rejected)
			if err != nil || admitted != 1 || rejected != 1 {
				t.Fatalf("admitted=%d rejected before provider call=%d: %v", admitted, rejected, err)
			}
		})
	}
}
