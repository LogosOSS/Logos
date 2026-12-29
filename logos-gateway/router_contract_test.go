package main

import (
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestGatewayCapacityStatsAndReset(t *testing.T) {
	g := &Gateway{maxInFlight: 1}
	if !g.acquire() {
		t.Fatal("first request was not admitted")
	}
	g.relayStarted()
	g.relayStarted()
	g.relayFinished()
	defer g.relayFinished()
	defer g.release()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"POST", "/v1/responses", 503}, {"HEAD", "/health", 200},
		{"GET", "/unpublished", 404}, {"TRACE", "/v1/models", 405}, {"GET", "/v1/../models", 400},
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s %s: %d", tc.method, tc.path, w.Code)
		}
	}
	for _, tc := range []struct {
		method, path   string
		peak, admitted float64
	}{
		{"GET", "/internal/gateway_relay_stats", 2, 2}, {"POST", "/internal/gateway_relay_stats/reset", 1, 0},
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		var doc map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || doc["active"] != 1.0 || doc["in_flight"] != 1.0 || doc["peak_concurrent_relays"] != tc.peak ||
			doc["admitted"] != tc.admitted || doc["rejected_total"] != 1.0 || doc["limit_enabled"] != true || doc["executor_kind"] != "goroutine" {
			t.Fatalf("incorrect stats %v", doc)
		}
	}
}

func TestGatewayBrowserOriginsAndHeaders(t *testing.T) {
	policy := parseOrigins("https://*.example.test:[*], https://exact.local/")
	for _, tc := range []struct {
		origin, method, requested string
		done                      bool
		status                    int
		allowed                   string
	}{
		{"https://sub.example.test:444", "POST", "Authorization, X-Request-Id", true, 200, "Authorization, X-Request-Id"},
		{"https://sub.example.test", "POST", "authorization,content-type,user-agent", true, 200, "authorization, content-type, user-agent"},
		{"https://exact.local", "POST", "User-Agent, X-Unknown", true, 200, "User-Agent"},
		{"https://elsewhere.test", "POST", "User-Agent", true, 403, ""},
		{"https://sub.example.test", "POST", "X-Unknown", true, 403, ""},
		{"https://sub.example.test", "TRACE", "", true, 403, ""},
		{"https://elsewhere.test", "GET", "", true, 403, ""},
		{"https://exact.local", "POST", "X-Api-Key", true, 200, "X-Api-Key"},
		{"https://origin.example.test", "POST", "Authorization", false, 200, ""},
	} {
		r := httptest.NewRequest("OPTIONS", "https://origin.example.test/v1/models", nil)
		r.TLS = &tls.ConnectionState{}
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Access-Control-Request-Method", tc.method)
		r.Header.Set("Access-Control-Request-Headers", tc.requested)
		w := httptest.NewRecorder()
		handled := policy.handle(w, r)
		if handled != tc.done || w.Code != tc.status || w.Header().Get("Access-Control-Allow-Headers") != tc.allowed || w.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Fatalf("%s %s headers=%s status=%d got=%v", tc.origin, tc.method, tc.requested, w.Code, w.Header())
		}
	}
}
func TestGatewayConnectionConfiguration(t *testing.T) {
	t.Setenv("GO_GATEWAY_POSTGRES_DSN", "")
	t.Setenv("DB_HOST", "::1")
	t.Setenv("DB_PORT", "5433")
	t.Setenv("DB_NAME", "logos")
	t.Setenv("DB_USER", "runner")
	t.Setenv("DB_PASSWORD", "a%b /")
	t.Setenv("PGSSLMODE", "verify-full")
	u, err := url.Parse(postgresDSN())
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	if u.Host != "[::1]:5433" || u.User.Username() != "runner" || password != "a%b /" || u.Query().Get("sslmode") != "verify-full" {
		t.Fatal("connection settings did not round-trip")
	}
	for _, target := range []string{"tcp://example.test", "http://example.test/?param=x", "https://test:pw@example.test", "https://example.test/#fragment"} {
		if _, err := orchestratorProxy(target); err == nil {
			t.Errorf("accepted invalid coordinator configuration %q", target)
		}
	}
	t.Setenv("GO_GATEWAY_DB_POOL_SIZE", "0")
	if err := run(); err == nil || !strings.Contains(err.Error(), "GO_GATEWAY_DB_POOL_SIZE") {
		t.Fatalf("invalid pool accepted: %v", err)
	}
	if dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN"); dsn != "" {
		t.Setenv("GO_GATEWAY_POSTGRES_DSN", dsn)
		t.Setenv("GO_GATEWAY_DB_POOL_SIZE", "2")
		for _, env := range []string{"LOGOS_GATEWAY_MAX_IN_FLIGHT", "LOGOS_STREAM_DRAIN_TIMEOUT_SECONDS", "LOGOS_GATEWAY_ASYNC_TIMEOUT_MS", "LOGOS_ORCHESTRATOR_URL"} {
			t.Run(env, func(t *testing.T) {
				t.Setenv(env, "invalid")
				if err := run(); err == nil || !strings.Contains(err.Error(), env) {
					t.Fatalf("%s startup result: %v", env, err)
				}
			})
		}
	}
}

type brokenRequestBody struct{}

func (brokenRequestBody) Read([]byte) (int, error) { return 0, errors.New("client disconnected") }
func (brokenRequestBody) Close() error             { return nil }

func TestAuthenticatedRequestFailuresAndCatalogAvailability(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires migrated gateway fixture")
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
	t.Setenv("LOGOS_MAX_BATCH_REQUEST_BYTES", "8")
	for _, tc := range []struct {
		method, path, body string
		status             int
		detail             string
	}{
		{"POST", "/v1/files", "oversized batch body", 413, "8 bytes"},
		{"DELETE", "/v1/responses", "", 404, "Not found"},
		{"POST", "/v1/audio/transcriptions", "broken form", 400, "multipart"},
		{"POST", "/v1/responses", `{"model":"x","previous_response_id":"old"}`, 400, "previous_response_id"},
		{"POST", "/v1/responses", `{"model":"logos-v1"}`, 503, "orchestrator"},
		{"POST", "/v1/responses", `{"model":"not-granted"}`, 404, "No permitted deployment"},
		{"POST", "/v1/models/bench-cloud-model/warmup", "", 202, `"status":"serving"`},
		{"POST", "/v1/models/missing-model/warmup", "", 404, "Model not found"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("X-Api-Key", "lg-bench-gw-0000")
		r.Header.Set("Content-Type", "application/json")
		if tc.path == "/v1/audio/transcriptions" {
			r.Header.Set("Content-Type", "multipart/form-data")
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.detail) {
			t.Fatalf("%s %s expected %d %q, got %d %s", tc.method, tc.path, tc.status, tc.detail, w.Code, w.Body.String())
		}
	}
	req := httptest.NewRequest("POST", "/v1/responses", nil)
	req.Header.Set("X-Api-Key", "lg-bench-gw-0000")
	req.Body = brokenRequestBody{}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("could not read body, got %d", w.Code)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("X-Api-Key", "lg-bench-gw-0000")
	w = httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 503 {
		t.Fatalf("unavailable auth store: %d", w.Code)
	}
	w = httptest.NewRecorder()
	if !g.serveCatalog(w, req, gatewayKey{id: 501}) || w.Code != 503 {
		t.Fatal("unavailable catalog did not return 503")
	}
	if _, f := g.namedDeployment(t.Context(), gatewayKey{id: 501}, http.Header{}, "bench-cloud-model", "responses"); f == nil || f.status != 503 {
		t.Fatal("unavailable deployment inventory did not return 503")
	}
}

func TestCatalogCursorContextWindowsAndPrefixCollision(t *testing.T) {
	items := []catalogEntry{
		{deployment: deployment{model: 1, name: "small"}, cloud: true, minimum: 1024, current: 2048, overall: 4096},
		{deployment: deployment{model: 2, name: "claude-small"}, description: "Real Claude model", cloud: true, overall: 8192},
		{deployment: deployment{model: 3, name: "local"}, local: true},
	}
	all := []deployment{items[0].deployment, items[1].deployment, items[2].deployment}
	m := items[0].openAI("alias")
	if m["id"] != "alias" || m["max_model_len"] != 1024 || m["max_model_len_current_max"] != 2048 || m["max_model_len_overall"] != 4096 {
		t.Fatalf("wrong windows %v", m)
	}
	for _, tc := range []struct {
		after, limit, first, last string
		more                      bool
		window                    any
	}{
		{"", "1", "small", "small", true, 1024}, {"small", "1", "claude-small", "claude-small", true, 8192}, {"claude-small", "1", "claude-local", "claude-local", false, nil},
	} {
		page := anthropicCatalog(items, all, url.Values{"after_id": {tc.after}, "limit": {tc.limit}})
		data := page["data"].([]map[string]any)
		if len(data) != 1 || page["first_id"] != tc.first || page["last_id"] != tc.last || page["has_more"] != tc.more || data[0]["max_input_tokens"] != tc.window {
			t.Fatalf("after %s: %v", tc.after, page)
		}
	}
	page := anthropicCatalog(items, all, url.Values{"after_id": {"claude-local"}})
	if page["first_id"] != nil || page["last_id"] != nil || page["has_more"] != false || len(page["data"].([]map[string]any)) != 0 {
		t.Fatalf("end cursor: %v", page)
	}
}

// The Anthropic listing has to expose model aliases the same way the OpenAI one
// does, or a Claude Code client that discovers models through GET /v1/models can
// never see or select a logical name such as local-most-powerful.
func TestAnthropicCatalogListsModelAliases(t *testing.T) {
	items := []catalogEntry{
		{deployment: deployment{model: 1, name: "big-model", aliases: []string{"local-most-powerful"}}, cloud: true, minimum: 4096, overall: 8192},
	}
	page := anthropicCatalog(items, []deployment{items[0].deployment}, url.Values{})
	data := page["data"].([]map[string]any)
	if len(data) != 2 {
		t.Fatalf("want the concrete model and its alias, got %d: %v", len(data), data)
	}
	var alias map[string]any
	for _, entry := range data {
		if entry["id"] == "local-most-powerful" {
			alias = entry
		}
	}
	if alias == nil {
		t.Fatalf("alias not listed under its own name: %v", data)
	}
	if alias["display_name"] != "local-most-powerful" {
		t.Errorf("alias display_name %v, want the alias itself", alias["display_name"])
	}
	if alias["max_input_tokens"] != 4096 {
		t.Errorf("alias window %v, want the model's minimum 4096", alias["max_input_tokens"])
	}
}

// An alias that resolves to the same id the model is listed under must be
// dropped, not appended twice: a duplicate id makes the after_id cursor hand
// the same entry back on the next page.
func TestAnthropicCatalogDeduplicatesCollidingAlias(t *testing.T) {
	items := []catalogEntry{
		{deployment: deployment{model: 1, name: "small", aliases: []string{"claude-small", "unique-alias"}}, cloud: true, minimum: 2048},
	}
	all := []deployment{items[0].deployment}
	page := anthropicCatalog(items, all, url.Values{})
	data := page["data"].([]map[string]any)
	ids := make([]string, 0, len(data))
	for _, entry := range data {
		ids = append(ids, entry["id"].(string))
	}
	if len(ids) != 2 || ids[0] != "claude-small" || ids[1] != "unique-alias" {
		t.Fatalf("ids %v, want [claude-small unique-alias] with the colliding alias deduplicated", ids)
	}
	next := anthropicCatalog(items, all, url.Values{"after_id": {"claude-small"}})
	nextData := next["data"].([]map[string]any)
	if len(nextData) != 1 || nextData[0]["id"] != "unique-alias" {
		t.Fatalf("cursor after claude-small repeated an id: %v", nextData)
	}
}
