package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/gateway/answerreuse"
)

func TestPinnedModelRoutingHonorsPrivacyCostAndProvider(t *testing.T) {
	allowed := []deployment{{model: 1, provider: 1, name: "m", providerName: "Worker", kind: "logosnode", privacy: "LOCAL", weightCost: 4}, {model: 1, provider: 2, name: "m", providerName: "OpenAI", kind: "cloud", privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER", weightCost: 4}}
	for _, tc := range []struct {
		privacy, provider string
		cost, want, code  int
	}{
		{"CLOUD_NOT_IN_EU_BY_US_PROVIDER", "", 4, 2, 0}, {"LOCAL", "", 4, 1, 0}, {"LOCAL", "OpenAI", 4, 0, 404}, {"CLOUD_NOT_IN_EU_BY_US_PROVIDER", "WORKER", 4, 1, 0},
		{"CLOUD_NOT_IN_EU_BY_US_PROVIDER", "2", 4, 2, 0}, {"CLOUD_NOT_IN_EU_BY_US_PROVIDER", "3", 4, 0, 403}, {"LOCAL", "", 5, 0, 404}, {"LOCAL", "", 1024, 1, 0},
	} {
		d, f := chooseNamed(allowed, namedPolicy{tc.privacy, tc.cost}, tc.provider, "chat/completions")
		if (f != nil && f.status != tc.code) || (f == nil && tc.code != 0) || d.provider != tc.want {
			t.Errorf("%+v chose %d, %v", tc, d.provider, f)
		}
	}
}
func TestNamedCacheScopeAndEligibility(t *testing.T) {
	h := http.Header{}
	h.Set("Logos-Context", "checkout")
	for _, tc := range []struct {
		k    gatewayKey
		want string
	}{{gatewayKey{id: 11}, "key:11:checkout"}, {gatewayKey{id: 10, team: 3}, "team:3:checkout"}} {
		scope, e := answerreuse.Scope(h, tc.k.team, tc.k.id)
		if e != nil || scope != tc.want {
			t.Error(scope, e)
		}
	}
	for _, tc := range []struct{ doc, want string }{
		{`{"model":"m","messages":[{"role":"user","content":" Where is {{order}} today? "}]}`, "Where is today?"},
		{`{"model":"m","tools":[],"messages":[{"role":"user","content":"Hi"}]}`, ""},
		{`{"stream":true,"messages":[{"role":"user","content":"Hi"}]}`, ""},
	} {
		if got := answerreuse.Question(parseObject([]byte(tc.doc)), "chat/completions", bodyStream(parseObject([]byte(tc.doc)))); got != tc.want {
			t.Fatalf("got %s", got)
		}
	}
	h.Set("Logos-Context", strings.Repeat("x", 201))
	if _, err := answerreuse.Scope(h, 0, 0); err == nil {
		t.Fatal("accepted long context")
	}
}

// The PostgreSQL fixture authorizes a cloud deployment and has no running Python
// service. Exercise the normal HTTP router, including the SDK's API key header.
func TestCloudCatalogWithoutOrchestrator(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires migrated gateway test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g := &Gateway{db: db, admission: newAdmission(db, "")}
	g.admission.keyStatement, err = db.Prepare(quotaQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.admission.keyStatement.Close()
	for _, path := range []string{"/v1/models", "/openai/models", "/v1/models/bench-cloud-model", "/openai/v1/models/bench-cloud-model",
		"/v1/model/info", "/openai/model/info"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Api-Key", "lg-bench-gw-0000")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != 200 || !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Body.String(), "bench-cloud-model") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	req := httptest.NewRequest("GET", "/v1/models?limit=1", nil)
	req.Header.Set("Authorization", "Bearer lg-bench-gw-0000")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"first_id"`) {
		t.Fatalf("Anthropic model API returned %s", w.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/v1/web-search", 405}, {"POST", "/v1/web-search", 422}, {"POST", "/openai/web-search", 422},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer lg-bench-gw-0000")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, req)
		if w.Code != tc.code {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func TestNamedCloudInferenceWithoutOrchestrator(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires migrated gateway test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var allowed bool
	err = db.QueryRow(`SELECT current_database() IN ('logos_gateway_test','logos_gateway_selection_test') AND EXISTS(SELECT 1 FROM api_keys WHERE key_value='lg-bench-gw-0000' AND id=501)`).Scan(&allowed)
	if err != nil || !allowed {
		t.Fatalf("dedicated gateway fixture required")
	}
	g := &Gateway{db: db, admission: newAdmission(db, "")}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(nonce[:])
	keyValue := "selection-" + suffix
	var testKey int
	if err := db.QueryRow(`INSERT INTO api_keys(key_value,name,key_type,team_id,user_id,environment,log,settings,is_active,use_custom_permissions)
		VALUES($1,$1,'developer',501,501,'test','BILLING','{}',true,true) RETURNING id`, keyValue).Scan(&testKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM log_entry WHERE api_key_id=$1", testKey)
		_, _ = db.Exec("DELETE FROM api_keys WHERE id=$1", testKey)
	})
	scope := "go-selection-" + suffix
	scoped := "team:501:" + scope
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM answer_cache WHERE context_id=$1`, scoped)
	})
	g.admission.keyStatement, err = db.Prepare(quotaQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.admission.keyStatement.Close()
	g.exactDeployments, err = db.Prepare(exactDeploymentQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.exactDeployments.Close()
	g.allDeployments, err = db.Prepare(allDeploymentsQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.allDeployments.Close()
	if err := g.admission.refreshProviderCaps(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.admission.caps.blocked.Store(&providerLease{time.Now().Add(time.Minute), map[int]bool{}})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-provider-token" {
			t.Errorf("incorrect provider URL or credential")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1}}`))
	}))
	t.Cleanup(provider.Close)
	var providerID int
	if err := db.QueryRow(`INSERT INTO providers(name,base_url,provider_type,cloud_provider_type,privacy_level,auth_name,auth_format,api_key)
		VALUES($1,$2,'cloud','openai','CLOUD_IN_EU_BY_US_PROVIDER','Authorization','Bearer {}','test-provider-token') RETURNING id`, keyValue, provider.URL).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM log_entry WHERE api_key_id=$1", testKey)
		_, _ = db.Exec("DELETE FROM api_key_provider_permissions WHERE api_key_id=$1", testKey)
		_, _ = db.Exec("DELETE FROM api_key_model_permissions WHERE api_key_id=$1", testKey)
		_, _ = db.Exec("DELETE FROM model_provider WHERE provider_id=$1", providerID)
		_, _ = db.Exec("DELETE FROM providers WHERE id=$1", providerID)
	})
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{"INSERT INTO model_provider(provider_id,model_id) VALUES ($1,501)", []any{providerID}},
		{"INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES ($1,$2)", []any{testKey, providerID}},
		{"INSERT INTO api_key_model_permissions(api_key_id,model_id) VALUES ($1,501)", []any{testKey}},
	} {
		if _, err := db.Exec(stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	g.client.Transport = provider.Client().Transport
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	var private, public int
	createPolicy := func(privacy string) int {
		var id int
		err := db.QueryRow(`INSERT INTO policies(name,api_key_id,threshold_privacy,threshold_cost) VALUES($1,$3,$2::threshold_enum,-1024) RETURNING id`, "selection-"+suffix, privacy, testKey).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec("DELETE FROM policies WHERE id=$1", id) })
		return id
	}
	private = createPolicy("LOCAL")
	public = createPolicy("CLOUD_NOT_IN_EU_BY_US_PROVIDER")
	for i := 0; i < 3; i++ {
		_, err := db.Exec(`INSERT INTO answer_cache(context_id,question_raw,question_normalized,embedding,intent,answer_template,source) VALUES($1,$2,$2,array_prepend(1::real,array_fill(0::real,ARRAY[383])),'customer-help','stored answer','seed')`, scoped, fmt.Sprintf("test question %d", i))
		if err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		question, scope, policy string
		code, calls             int
		hit                     bool
	}{
		{"absent question", scope, strconv.Itoa(public), 200, 1, false},
		{"test question 0", scope, strconv.Itoa(public), 200, 1, true},
		{"test question 0", scope + "-other", strconv.Itoa(public), 200, 2, false},
		{"test question 0", "", strconv.Itoa(private), 404, 2, false},
		{"invalid policy", "", "not-an-id", 400, 2, false},
	}
	for _, tc := range tests {
		doc, _ := json.Marshal(map[string]any{"model": "bench-cloud-model", "messages": []map[string]string{{"role": "user", "content": tc.question}}})
		r, err := http.NewRequest("POST", server.URL+"/openai/chat/completions", strings.NewReader(string(doc)))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Api-Key", keyValue)
		r.Header.Set("Policy", tc.policy)
		if tc.scope != "" {
			r.Header.Set("Logos-Context", tc.scope)
		}
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var reply object
		err = json.NewDecoder(res.Body).Decode(&reply)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.code || int(calls.Load()) != tc.calls || (res.Header.Get("X-Logos-Cache") == "hit") != tc.hit {
			t.Fatalf("question=%s, status %d, body %s, provider calls %d", tc.question, res.StatusCode, reply, calls.Load())
		}
	}
}

func TestNamedModelAndAliasUseLiveCloudRoutingOrder(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable gateway database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id int
	if err = tx.QueryRow(`INSERT INTO providers(name, provider_type, cloud_provider_type, base_url, privacy_level,
	    auth_name, auth_format,api_key) VALUES('routing-test-cloud','cloud','openai','https://synthetic.example',
	    'CLOUD_IN_EU_BY_US_PROVIDER','Authorization','Bearer {}','') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"INSERT INTO model_provider(provider_id,model_id) VALUES($1,501)",
		"INSERT INTO team_provider_permissions(provider_id,team_id) VALUES($1,501)",
	} {
		if _, err = tx.Exec(stmt, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Exec("INSERT INTO model_aliases(model_id,alias) VALUES(501,'routing-test-alias')"); err != nil {
		t.Fatal(err)
	}
	exact, err := tx.Prepare(exactDeploymentQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer exact.Close()
	all, err := tx.Prepare(allDeploymentsQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer all.Close()
	g := Gateway{exactDeployments: exact, allDeployments: all}
	verify := func(want int) {
		t.Helper()
		for _, name := range []string{"bench-cloud-model", "routing-test-alias"} {
			ds, err := g.deployments(t.Context(), 501, name)
			if err != nil {
				t.Fatal(err)
			}
			got, denied := chooseNamed(ds, namedPolicy{privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER", cost: -1024}, "", "chat/completions")
			if denied != nil || got.provider != want {
				t.Fatalf("%s chose %d, want %d: %v", name, got.provider, want, denied)
			}
		}
	}
	verify(501)
	if _, err = tx.Exec("UPDATE providers SET cloud_routing_position=(SELECT min(cloud_routing_position)-1 FROM providers) WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	verify(id)
}
