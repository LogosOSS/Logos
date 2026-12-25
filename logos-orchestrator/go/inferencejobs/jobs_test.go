package inferencejobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/lib/pq"
	"io"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testKeys struct {
	team    atomic.Int32
	enabled atomic.Bool
}

func newKeys() *testKeys { k := &testKeys{}; k.enabled.Store(true); k.team.Store(20); return k }
func (k *testKeys) owner() identity.Caller {
	team := int(k.team.Load())
	return identity.Caller{ID: 1, Team: &team, Kind: "developer", Environment: "test"}
}
func (k *testKeys) Lookup(_ context.Context, token string) (identity.Caller, error) {
	if token == "fixture-private" && k.enabled.Load() {
		return k.owner(), nil
	}
	if token == "other" {
		other := k.owner()
		other.ID = 2
		other.Role = "logos_admin"
		return other, nil
	}
	return identity.Caller{}, sql.ErrNoRows
}
func (k *testKeys) BatchKey(_ context.Context, id int) (identity.Caller, error) {
	if id == 1 && k.enabled.Load() {
		return k.owner(), nil
	}
	return identity.Caller{}, sql.ErrNoRows
}
func (k *testKeys) Agent(context.Context, int) (identity.Caller, error) {
	return identity.Caller{}, sql.ErrNoRows
}
func localTarget(*http.Request, identity.Caller, map[string]any) (string, int64, int64, bool, int, string) {
	return "local", 4, 0, false, 0, ""
}
func request(m http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://fixture.invalid"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Logos-Gateway-Local-Deployment", "4/~3,5")
	r.Header.Set("X-Arbitrary-API-Secret", "fixture-secondary")
	r.Header.Set("Cookie", "fixture-cookie")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	return w
}

func TestCloudSubmissionStaysAtGateway(t *testing.T) {
	k := newKeys()
	calls := 0
	gateway := &gatewayclient.Proxy{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/jobs/openai/embeddings" || r.Header.Get("Authorization") != "Bearer fixture-private" || r.Header.Get("X-Logos-Provider") != "13" || !bytes.Contains(data, []byte(`"model":"cloud"`)) || bytes.Contains(data, []byte("stream_options")) {
			t.Fatal(r.URL, r.Header, string(data))
		}
		calls++
		w.WriteHeader(202)
	})}
	route := func(*http.Request, identity.Caller, map[string]any) (string, int64, int64, bool, int, string) {
		return "cloud", 4, 13, true, 0, ""
	}
	api := New(nil, &identity.Public{Store: k}, k, route, nil, gateway, nil)
	mux := http.NewServeMux()
	api.Routes(mux)
	res := request(mux, "POST", "/jobs/openai/embeddings", "fixture-private", `{"stream":true,"stream_options":{},"input":"x"}`)
	if res.Code != 202 || calls != 1 {
		t.Fatal(res.Code, calls)
	}
	for _, tc := range []struct {
		path, body, token string
		code              int
	}{
		{"/jobs/v1/%65mbeddings", "{}", "fixture-private", 404}, {"/jobs/v1/embeddings", "{}", "invalid", 401},
		{"/jobs/v1/files", "{}", "fixture-private", 404}, {"/jobs/v1/embeddings", `{"model":3}`, "fixture-private", 400},
		{"/jobs/v1/embeddings", `{"_logos_multipart":{}}`, "fixture-private", 400},
	} {
		r := request(mux, "POST", tc.path, tc.token, tc.body)
		if r.Code != tc.code {
			t.Fatal(tc, r.Code, r.Body.String())
		}
	}
	if calls != 1 {
		t.Fatal("unexpected cloud forwarding")
	}
}

func jobsDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires the isolated orchestrator test database")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	var database string
	if err = admin.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_test" {
		t.Fatal("use logos_orchestrator_test", err)
	}
	var raw [8]byte
	rand.Read(raw[:])
	schema := "jobs_ci_" + hex.EncodeToString(raw[:])
	if _, err = admin.Exec("CREATE SCHEMA " + pq.QuoteIdentifier(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, e := admin.Exec("DROP SCHEMA " + pq.QuoteIdentifier(schema) + " CASCADE")
		if e != nil {
			t.Error(e)
		}
		admin.Close()
	})
	if strings.HasPrefix(dsn, "postgres") {
		u, e := url.Parse(dsn)
		if e != nil {
			t.Fatal(e)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " search_path=" + schema
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`CREATE TYPE job_status_enum AS ENUM ('pending','running','success','failed');
    CREATE TABLE jobs(id serial primary key,status job_status_enum not null,request_payload jsonb not null,result_payload jsonb,error_message text,created_at timestamptz not null default now(),updated_at timestamptz not null default now(),api_key_id integer,team_id integer,user_id integer,environment text)`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestDispatchPreservesSubmittedAliasWithoutChangingPinnedTarget(t *testing.T) {
	keys := newKeys()
	doc := snapshot{
		Executor: native, Path: "v1/chat/completions", KeyID: 1, Team: keys.owner().Team,
		Body: map[string]any{"model": "fixture-alias"}, Model: "local", ModelID: 4,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	job := work{key: sql.NullInt64{Int64: 1, Valid: true}, team: sql.NullInt64{Int64: 20, Valid: true}, payload: raw}
	execute := func(w http.ResponseWriter, r *http.Request, _ identity.Caller) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "local" || protocols.JobModel(r.Context()) != 4 {
			t.Fatal("wrong execution target", body, err)
		}
		if protocols.JobRequestedModel(r.Context()) != "fixture-alias" || protocols.JobVirtualModel(r.Context()) != "" {
			t.Fatal("submitted alias must survive dispatch without setting a virtual policy")
		}
		publicJSON(w, 200, map[string]string{"answer": "ok"})
	}
	api := New(nil, nil, keys, nil, execute, nil, nil)
	if _, failure := api.dispatch(t.Context(), job); failure != "" {
		t.Fatal(failure)
	}
}

func TestFencedRecoveryAndKeyScopedResults(t *testing.T) {
	db := jobsDB(t)
	keys := newKeys()
	var calls atomic.Int32
	execute := func(w http.ResponseWriter, r *http.Request, caller identity.Caller) {
		calls.Add(1)
		b, err := io.ReadAll(r.Body)
		p, e := decodeObject(b)
		if err != nil || e != nil || r.URL.Path != "/v1/chat/completions" || p["model"] != "local" || protocols.JobVirtualModel(r.Context()) != "logos-v1__policy_default=false_privacy=LOCAL" || protocols.JobModel(r.Context()) != 4 || p["input"] != "A\x00B" || p["stream"] != false || p["stream_options"] != nil || r.Header.Get("X-Logos-Gateway-Local-Deployment") != "4/~3,5" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || caller.ID != 1 {
			t.Error("wrong resumed execution scope", p, err, e)
		}
		publicJSON(w, 200, map[string]string{"answer": "ok\x00!"})
	}
	api := New(db, &identity.Public{Store: keys}, keys, localTarget, execute, nil, nil)
	m := http.NewServeMux()
	api.Routes(m)
	const body = `{"model":"logos-v1__policy_default=false_privacy=LOCAL","stream":true,"stream_options":{},"input":"A\u0000B"}`
	submit := func() int64 {
		t.Helper()
		resp := request(m, "POST", "/jobs/v1/chat/completions", "fixture-private", body)
		if resp.Code != 202 {
			t.Fatal(resp.Body.String())
		}
		var result struct {
			ID  int64  `json:"job_id"`
			URL string `json:"status_url"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.ID < 1 || resp.Header().Get("Location") != result.URL {
			t.Fatal(result, err)
		}
		return result.ID
	}
	id := submit()
	path := fmt.Sprintf("/jobs/%d", id)
	status := func(token string) *httptest.ResponseRecorder { return request(m, "GET", path, token, "") }
	if w := status("fixture-private"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"pending"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	var history string
	if err := db.QueryRow("SELECT request_payload::text FROM jobs WHERE id=$1", id).Scan(&history); err != nil || strings.Contains(history, "fixture-private") || strings.Contains(history, "fixture-secondary") || strings.Contains(history, "fixture-cookie") {
		t.Fatal("unredacted history", err)
	}
	if w := status("other"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	keys.team.Store(22)
	if w := status("fixture-private"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	keys.team.Store(20)
	other := New(db, api.auth, keys, localTarget, execute, nil, nil)
	var won atomic.Int32
	var wg sync.WaitGroup
	for _, worker := range []*API{api, other} {
		wg.Go(func() {
			j, e := worker.claim(t.Context())
			if e == nil {
				won.Add(1)
				worker.process(t.Context(), j)
			} else if e != sql.ErrNoRows {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 || calls.Load() != 1 {
		t.Fatal("work dispatched repeatedly", won.Load(), calls.Load())
	}
	if w := status("fixture-private"); w.Code != 200 || !strings.Contains(w.Body.String(), `"answer": "ok!"`) && !strings.Contains(w.Body.String(), `"answer":"ok!"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	third := submit()
	leased, e := other.claim(t.Context())
	if e != nil || leased.id != third {
		t.Fatal(leased, e)
	}
	if _, e = db.Exec("UPDATE jobs SET updated_at=now()-interval '10 minutes' WHERE id=$1", third); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(`INSERT INTO jobs(status,request_payload,updated_at) VALUES('running','{"gateway_expires_at":"2020-01-01"}',now()-interval '1 hour'),('pending','{"kind":"benchmark"}',now())`); e != nil {
		t.Fatal(e)
	}
	if e = api.maintain(t.Context(), nil); e != nil {
		t.Fatal(e)
	}
	if _, e = api.claim(t.Context()); e != sql.ErrNoRows {
		t.Fatal("redispatched non-pending work", e)
	}
	path = fmt.Sprintf("/jobs/%d", third)
	if w := status("fixture-private"); w.Code != 500 || !strings.Contains(w.Body.String(), "interrupted") {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, e = db.Exec(`UPDATE jobs SET status='success',result_payload='{"status_code":500,"data":{"error":{"message":"maximum context length exceeded","param":"input"}}}' WHERE id=$1`, third); e != nil {
		t.Fatal(e)
	}
	if w := status("fixture-private"); w.Code != 400 || !strings.Contains(w.Body.String(), "context_length_exceeded") || !strings.Contains(w.Body.String(), `"param":"input"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	fourth := submit()
	j, e := api.claim(t.Context())
	if e != nil || j.id != fourth {
		t.Fatal(j, e)
	}
	keys.enabled.Store(false)
	api.process(t.Context(), j)
	keys.enabled.Store(true)
	path = fmt.Sprintf("/jobs/%d", fourth)
	if w := status("fixture-private"); w.Code != 500 || !strings.Contains(w.Body.String(), "owner") {
		t.Fatal(w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatal("dispatched after key revocation")
	}
}

func TestRunningWorkerDrainsNewlySubmittedJobs(t *testing.T) {
	db := jobsDB(t)
	keys := newKeys()
	api := New(db, &identity.Public{Store: keys}, keys, localTarget, func(w http.ResponseWriter, r *http.Request, k identity.Caller) { w.Write([]byte(`{"ok":true}`)) }, nil, nil)
	mux := http.NewServeMux()
	api.Routes(mux)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); api.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for i := 0; i < 18; i++ {
		if r := request(mux, "POST", "/jobs/openai/completions", "fixture-private", `{"prompt":"test","model":"local"}`); r.Code != 202 {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
		var completed int
		if err := db.QueryRow(`SELECT count(*) FROM jobs WHERE status='success'`).Scan(&completed); err != nil {
			t.Fatal(err)
		}
		if completed == 18 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("pending jobs remained")
}

func TestSelectionFailureIsReturnedByPollingTheSubmittedJob(t *testing.T) {
	db := jobsDB(t)
	keys := newKeys()
	target := func(*http.Request, identity.Caller, map[string]any) (string, int64, int64, bool, int, string) {
		return "", 0, 0, false, 404, "Unknown model"
	}
	calls := 0
	run := func(w http.ResponseWriter, r *http.Request, _ identity.Caller) {
		raw, _ := io.ReadAll(r.Body)
		body, err := decodeObject(raw)
		if err != nil || body["model"] != "missing" {
			t.Fatal(body, err)
		}
		calls++
		identity.PublicError(w, 404, "Unknown model")
	}
	service := New(db, &identity.Public{Store: keys}, keys, target, run, nil, nil)
	m := http.NewServeMux()
	service.Routes(m)
	if w := request(m, "POST", "/jobs/v1/responses", "fixture-private", `{"previous_response_id":"old"}`); w.Code != 400 {
		t.Fatal(w.Code)
	}
	w := request(m, "POST", "/jobs/openai/score", "fixture-private", `{"model":"missing"}`)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	job, err := service.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	service.process(t.Context(), job)
	w = request(m, "GET", fmt.Sprintf("/jobs/%d", job.id), "fixture-private", "")
	if w.Code != 404 || !strings.Contains(w.Body.String(), "Unknown model") || calls != 1 {
		t.Fatal(w.Code, w.Body.String(), calls)
	}
}

func TestJobPublicOriginIsConfigurationOnly(t *testing.T) {
	a := new(API)
	for _, origin := range []string{"https://user@example.invalid", "ftp://example.invalid", "http://example.invalid/path", "http://example.invalid?", "https://example.invalid/#f", "/"} {
		if a.SetPublicOrigin(origin) == nil {
			t.Errorf("accepted %q", origin)
		}
	}
	for _, origin := range []string{"", "https://public.example:443/"} {
		if err := a.SetPublicOrigin(origin); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLateSuccessCannotReplaceInterruptedJob(t *testing.T) {
	db := jobsDB(t)
	keys := newKeys()
	auth := &identity.Public{Store: keys}
	peer := New(db, auth, keys, localTarget, nil, nil, nil)
	calls := 0
	execute := func(w http.ResponseWriter, r *http.Request, _ identity.Caller) {
		calls++
		// Expire the original owner while it is still waiting for a response.
		if _, err := db.Exec("UPDATE jobs SET updated_at=now()-interval '10 minutes' WHERE status='running'"); err != nil {
			t.Fatal(err)
		}
		if err := peer.maintain(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		publicJSON(w, 200, map[string]string{"answer": "late"})
	}
	api := New(db, auth, keys, localTarget, execute, nil, nil)
	mux := http.NewServeMux()
	api.Routes(mux)
	if resp := request(mux, "POST", "/jobs/v1/chat/completions", "fixture-private", `{"model":"local","input":"hello"}`); resp.Code != 202 {
		t.Fatal(resp.Code, resp.Body.String())
	}
	j, err := api.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	api.process(t.Context(), j)
	var interrupted bool
	err = db.QueryRow("SELECT status='failed' AND error_message='Local inference job interrupted' AND result_payload IS NULL FROM jobs WHERE id=$1", j.id).Scan(&interrupted)
	if err != nil || !interrupted || calls != 1 {
		t.Fatal("late result changed the terminal state", interrupted, calls, err)
	}
	if _, err = peer.claim(t.Context()); err != sql.ErrNoRows {
		t.Fatal("retried interrupted job", err)
	}
}

func TestDispatchRestoresAnswerContextWithoutCredentials(t *testing.T) {
	keys := newKeys()
	for _, tc := range []struct {
		name, selector, wantSelector string
		headers                      http.Header
		wantScope                    string
	}{
		{"automatic", "", "4/~3", http.Header{"Logos-Context": {"support"}}, "support"},
		{"candidate list", "4/~3,5", "4/~3,5", http.Header{"Logos_context": {"course"}}, "course"},
		{"explicit pin", "4/3", "4/3", http.Header{"Logos-Context": {"shop"}}, "shop"},
		{"blank disables alias", "4/~3", "4/~3", http.Header{"Logos-Context": {""}, "Logos_context": {"shop"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.headers
			if tc.selector != "" {
				h.Set("X-Logos-Gateway-Local-Deployment", tc.selector)
			}
			for _, name := range []string{"Authorization", "Cookie", "X-API-Key", "X-Logos-Context-Secret", "X-Extra"} {
				h.Set(name, "fixture-private")
			}
			doc := snapshot{Executor: native, Path: "v1/chat/completions", KeyID: 1, Team: keys.owner().Team,
				Body: map[string]any{"model": "local"}, Model: "local", ModelID: 4, ProviderID: 3, Headers: storedHeaders(h)}
			raw, err := json.Marshal(doc)
			if err != nil || bytes.Contains(raw, []byte("fixture-private")) {
				t.Fatal("private header persisted", err)
			}
			execute := func(w http.ResponseWriter, r *http.Request, _ identity.Caller) {
				if r.Header.Get("Logos-Context") != tc.wantScope || r.Header.Get("X-Logos-Gateway-Local-Deployment") != tc.wantSelector {
					t.Fatalf("context=%q, selector=%q", r.Header.Get("Logos-Context"), r.Header.Get("X-Logos-Gateway-Local-Deployment"))
				}
				for name := range r.Header {
					if name != "Content-Type" && name != "Logos-Context" && name != "X-Logos-Gateway-Local-Deployment" {
						t.Fatalf("unexpected replayed header %q", name)
					}
				}
				publicJSON(w, 200, map[string]string{"answer": "ok"})
			}
			api := New(nil, nil, keys, nil, execute, nil, nil)
			job := work{key: sql.NullInt64{Int64: 1, Valid: true}, team: sql.NullInt64{Int64: 20, Valid: true}, payload: raw}
			if _, failure := api.dispatch(t.Context(), job); failure != "" {
				t.Fatal(failure)
			}
		})
	}
}
