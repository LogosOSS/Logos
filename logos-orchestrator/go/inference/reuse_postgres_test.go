package inference

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/inferencejobs"
	"logos.local/orchestrator/worker"
)

type fixtureEncoder struct{}

func (fixtureEncoder) Encode(context.Context, string) ([]float32, error) {
	v := make([]float32, 384)
	v[0] = 1
	return v, nil
}

type routingFixture struct {
	candidates      *sql.Stmt
	db              *sql.DB
	name            string
	model, provider int
	key             identity.Caller
	insert          func(string, ...any) int
	exec            func(string, ...any)
}

func newRoutingFixture(t *testing.T) routingFixture {
	t.Helper()
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a migrated orchestrator test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_test" {
		t.Fatal(database, err)
	}

	name := fmt.Sprintf("fixture-routing-%d", time.Now().UnixNano())
	insert := func(query string, args ...any) int {
		t.Helper()
		var id int
		if err := db.QueryRow(query, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	team := insert("INSERT INTO teams(name) VALUES($1) RETURNING id", name)
	t.Cleanup(func() { db.Exec("DELETE FROM teams WHERE id=$1", team) })
	key := identity.Caller{Team: &team, LogLevel: "BILLING", ID: insert("INSERT INTO api_keys(name,key_value,team_id,use_custom_permissions) VALUES($1,$1,$2,true) RETURNING id", name, team)}
	t.Cleanup(func() { db.Exec("DELETE FROM api_keys WHERE id=$1", key.ID) })
	model := insert("INSERT INTO models(name) VALUES($1) RETURNING id", name)
	t.Cleanup(func() { db.Exec("DELETE FROM models WHERE id=$1", model) })
	provider := insert("INSERT INTO providers(name,auth_name,auth_format,provider_type,privacy_level) VALUES($1,'','{}','logosnode','LOCAL') RETURNING id", name)
	t.Cleanup(func() { db.Exec("DELETE FROM providers WHERE id=$1", provider) })
	exec("INSERT INTO model_provider(model_id,provider_id) VALUES($1,$2)", model, provider)
	exec("INSERT INTO api_key_model_permissions(api_key_id,model_id) VALUES($1,$2)", key.ID, model)
	exec("INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES($1,$2)", key.ID, provider)
	t.Cleanup(func() { db.Exec("DELETE FROM log_entry WHERE api_key_id=$1", key.ID) })
	candidates, err := db.PrepareContext(t.Context(), string(identity.InferenceCandidates))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { candidates.Close() })
	return routingFixture{db: db, candidates: candidates, name: name, model: model, provider: provider, key: key, insert: insert, exec: exec}
}

func TestCacheAndVirtualRoutingUseCurrentDeploymentGrants(t *testing.T) {
	f := newRoutingFixture(t)
	db, name, model, provider, key := f.db, f.name, f.model, f.provider, f.key
	insert, exec, team := f.insert, f.exec, *key.Team
	scope := fmt.Sprintf("team:%d:help", team)
	t.Cleanup(func() { db.Exec("DELETE FROM answer_cache WHERE context_id=$1", scope) })
	seed := func(question string) {
		exec(`INSERT INTO answer_cache(context_id,question_raw,question_normalized,embedding,intent,answer_template,source)
VALUES($1,$2,$2,array_prepend(1::real,array_fill(0::real,ARRAY[383])),'help','stored answer','seed')`, scope, question)
	}
	for _, q := range []string{"question", "another question"} {
		seed(q)
	}
	a := API{DB: db, Candidates: f.candidates, Workers: worker.NewRegistry(time.Minute), Classifier: &classification.LiveCatalog{DB: db, Encoder: fixtureEncoder{}}}
	raw, _ := json.Marshal(map[string]any{"model": name, "messages": []any{map[string]string{"role": "user", "content": "question"}}})
	request := func(h http.Header, modelName string, hit bool) {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		r.Header = h.Clone()
		w := httptest.NewRecorder()
		_, served := a.cachedAnswer(w, r, key, "v1/chat/completions", raw, modelName, time.Now(), time.Minute)
		if served != hit || (w.Header().Get("X-Logos-Cache") == "hit") != hit || strings.Contains(w.Body.String(), "stored answer") != hit {
			t.Fatalf("hit=%t, want %t; HTTP %d %s", served, hit, w.Code, w.Body)
		}
	}
	h := http.Header{"Logos-Context": {"help"}}
	request(h, name, false)
	seed("third question")
	request(h, name, true)
	h.Set("Logos-Logging", "FULL")
	request(h, name, true)
	var count, full int
	if err := db.QueryRow("SELECT count(*),count(response_payload) FROM log_entry WHERE api_key_id=$1 AND cache_hit AND cost_finalized AND settled_cost_micro_cents=0", key.ID).Scan(&count, &full); err != nil || count != 2 || full != 1 {
		t.Fatal(count, full, err)
	}
	var hits int
	if err := db.QueryRow("SELECT sum(hit_count) FROM answer_cache WHERE context_id=$1", scope).Scan(&hits); err != nil || hits != 2 {
		t.Fatal(hits, err)
	}
	h.Set("Logos-Context", "unrelated")
	request(h, name, false)
	h.Set("Logos-Context", "help")
	h.Set("Policy", "-1")
	request(h, name, false)
	h.Del("Policy")
	h.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/~%d", model, provider))
	request(h, name, true)
	h.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/~0", model))
	request(h, name, false)
	h.Del("X-Logos-Gateway-Local-Deployment")
	exec("UPDATE providers SET reserved=true WHERE id=$1", provider)
	request(h, name, false)
	exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$2)", team, provider)
	request(h, name, true)
	exec("DELETE FROM api_key_provider_permissions WHERE api_key_id=$1 AND provider_id=$2", key.ID, provider)
	request(h, name, false)
	request(h, "", false)

	cloud := insert("INSERT INTO providers(name,auth_name,auth_format,provider_type,privacy_level) VALUES($1,'','{}','cloud','CLOUD_NOT_IN_EU_BY_US_PROVIDER') RETURNING id", name+"-cloud")
	defer db.Exec("DELETE FROM providers WHERE id=$1", cloud)
	exec("INSERT INTO model_provider(model_id,provider_id) VALUES($1,$2)", model, cloud)
	exec("INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES($1,$2)", key.ID, cloud)
	request(h, name, false)
	virtual := "logos-v1.0__policy_default=false__policy_privacy=LOCAL"
	request(h, virtual, false)
	request(h, "logos-v1", true)

	for _, tc := range []struct {
		hints  []string
		status int
	}{
		{[]string{name}, 403}, // The key's local grant was revoked.
		{[]string{name + "-cloud", name}, 400},
		{[]string{name + "-cloud," + name}, 400},
		{[]string{strings.ToUpper(name) + "-CLOUD"}, 200},
		{[]string{fmt.Sprint(cloud)}, 200},
	} {
		h["X-Logos-Provider"] = tc.hints
		ds, f := a.choices(t.Context(), key, h, name, nil, "")
		if tc.status != 200 {
			if f == nil || f.code != tc.status || len(ds) > 0 {
				t.Fatal(tc, ds, f)
			}
		} else if f != nil || len(ds) != 1 || !ds[0].pinCloud || ds[0].provider != int64(cloud) {
			t.Fatal(tc, ds, f)
		}
	}
	h.Del("X-Logos-Provider")
	if ds, f := a.choices(t.Context(), key, h, name, nil, "logosnode"); f == nil || f.code != 404 || len(ds) > 0 {
		t.Fatal("cloud used for local request", ds, f)
	}
	h.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/~%d", model, provider))
	if ds, f := a.choices(t.Context(), key, h, "", nil, ""); f == nil || f.code != 400 || len(ds) > 0 {
		t.Fatal("unnamed pinned request", ds, f)
	}
	h.Del("X-Logos-Gateway-Local-Deployment")
	if ds, f := a.choices(t.Context(), key, h, "logos-v1", nil, ""); f != nil || len(ds) != 1 || ds[0].provider != int64(cloud) || !ds[0].pinCloud {
		t.Fatal(ds, f)
	}
	if ds, f := a.choices(t.Context(), key, h, virtual, nil, ""); f == nil || f.code != 404 || len(ds) != 0 {
		t.Fatal(ds, f)
	}
	if ds, f := a.choices(t.Context(), key, h, name, map[string]any{"model": virtual}, ""); f == nil || f.code != 404 || len(ds) != 0 {
		t.Fatal("lost virtual policy on revalidation", ds, f)
	}
}

func TestQueuedAnswerReuseAndContextValidation(t *testing.T) {
	f := newRoutingFixture(t)
	// Keep the worker's claims confined to this test's jobs on one connection.
	f.db.SetMaxOpenConns(1)
	f.exec("CREATE TEMP TABLE jobs (LIKE public.jobs INCLUDING DEFAULTS)")
	scope := fmt.Sprintf("team:%d:help", *f.key.Team)
	t.Cleanup(func() { f.db.Exec("DELETE FROM answer_cache WHERE context_id=$1", scope) })
	for _, q := range []string{"question", "another question", "third question"} {
		f.exec(`INSERT INTO answer_cache(context_id,question_raw,question_normalized,embedding,intent,answer_template,source)
VALUES($1,$2,$2,array_prepend(1::real,array_fill(0::real,ARRAY[383])),'help','stored answer','seed')`, scope, q)
	}
	a := API{DB: f.db, Candidates: f.candidates, Workers: worker.NewRegistry(time.Minute), QueueTimeout: time.Second}
	keys := identity.Postgres{DB: f.db}
	jobs := inferencejobs.New(f.db, &identity.Public{Store: keys}, keys, a.JobTarget, a.ServeJob, nil, nil)
	mux := http.NewServeMux()
	jobs.Routes(mux)
	call := func(req *http.Request) *httptest.ResponseRecorder {
		req.Header.Set("Authorization", "Bearer "+f.name)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}
	submit := func(name, value string) string {
		t.Helper()
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"question"}]}`, f.name)
		req := httptest.NewRequest("POST", "/jobs/v1/chat/completions", strings.NewReader(body))
		req.Header.Set(name, value)
		w := call(req)
		if w.Code != 202 || w.Header().Get("Location") == "" {
			t.Fatal(w.Code, w.Body)
		}
		return w.Header().Get("Location")
	}
	hit := submit("Logos_context", "help")
	invalid := submit("Logos-Context", strings.Repeat("x", 500))
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); jobs.Run(ctx) }()
	defer func() { stop(); <-done }()
	for {
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE status IN ('success','failed')").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w := call(httptest.NewRequest("GET", hit, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "stored answer") || !strings.Contains(w.Body.String(), `"answer_reuse"`) || !strings.Contains(w.Body.String(), `"entry_id"`) {
		t.Fatal("missing cached job result", w.Code, w.Body)
	}
	w = call(httptest.NewRequest("GET", invalid, nil))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "logos-context must be at most 200 characters") {
		t.Fatal("invalid context did not become a job error", w.Code, w.Body)
	}
}
