package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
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
		scope, e := cacheScope(h, tc.k)
		if e != nil || scope != tc.want {
			t.Error(scope, e)
		}
	}
	for _, tc := range []struct{ doc, want string }{
		{`{"model":"m","messages":[{"role":"user","content":" Where is {{order}} today? "}]}`, "Where is today?"},
		{`{"model":"m","tools":[],"messages":[{"role":"user","content":"Hi"}]}`, ""},
		{`{"stream":true,"messages":[{"role":"user","content":"Hi"}]}`, ""},
	} {
		if got := reusableQuestion(parseObject([]byte(tc.doc)), "chat/completions"); got != tc.want {
			t.Fatalf("got %s", got)
		}
	}
	h.Set("Logos-Context", strings.Repeat("x", 201))
	if _, err := cacheScope(h, gatewayKey{}); err == nil {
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
	for _, path := range []string{"/v1/models", "/openai/models", "/v1/models/bench-cloud-model", "/openai/v1/models/bench-cloud-model"} {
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
}
