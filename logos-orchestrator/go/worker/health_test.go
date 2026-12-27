package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/internal/testdb"
)

type catalogRows struct {
	d   []Deployment
	err error
}

func (c catalogRows) Deployments(context.Context) ([]Deployment, error) { return c.d, c.err }

func TestHealthReportsAndPermission(t *testing.T) {
	t.Setenv("LOGOS_VERSION", "v1.2.3")
	a, b := "local", "shared"
	r := NewRegistry(time.Minute)
	r.sessions[1] = &session{Snapshot: Snapshot{Heartbeat: time.Now(), Capabilities: []string{a, b}, Runtime: map[string]json.RawMessage{"lanes": json.RawMessage(`[{"model":"local","runtime_state":"sleeping"}]`)}}}
	h := Health{Cloud: func(context.Context) ([]gatewayclient.ProviderHealth, error) {
		return []gatewayclient.ProviderHealth{{Name: "fixture", State: "up"}}, nil
	}, Registry: r, Inventory: catalogRows{d: []Deployment{{1, true, &a}, {1, true, &b}, {3, false, &b}}}, Secret: "test-secret", RPM: 2}
	mux := http.NewServeMux()
	h.Routes(mux)
	call := func(path, token string, want int) string {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		if token != "" {
			req.Header.Set("Authorization", token)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s = %d, want %d", path, w.Code, want)
		}
		return w.Body.String()
	}
	for _, token := range []string{"", "Bearer invalid"} {
		call("/internal/model_health", token, 401)
	}
	got := call("/internal/model_health", "Bearer test-secret", 200)
	if strings.Contains(got, `"version"`) || !strings.Contains(got, `{"name":"local","status":"UP"}`) || !strings.Contains(got, `{"name":"shared","status":"UP"}`) {
		t.Fatal(got)
	}
	r.sessions[1].Runtime["node_health"] = json.RawMessage(`{"healthy":false}`)
	if !strings.Contains(call("/internal/model_health", "test-secret", 200), `"DEGRADED"`) {
		t.Fatal("missing node health")
	}
	got = call("/health", "", 200)
	if strings.Contains(got, "shared") || !strings.Contains(got, `"cloud_models":"UP"`) {
		t.Fatal(got)
	}
	delete(r.sessions, 1)
	if !strings.Contains(call("/health", "", 503), "Cloud models may still be served") {
		t.Fatal("cloud unavailable")
	}
	if body := call("/health", "", 429); strings.Contains(body, `"version"`) {
		t.Fatal(body)
	}
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.RemoteAddr = "203.0.113.78:1234"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("second client received %d, want 503", rec.Code)
	}
	h.RPM = 0
	h.Inventory = catalogRows{err: errors.New("unavailable")}
	if !strings.Contains(call("/health", "", 503), "No cloud models are configured") {
		t.Fatal("database failure")
	}
	h.Secret = ""
	call("/internal/model_health", "test-secret", 403)
}

func TestHealthLimiterAcrossTrustedHops(t *testing.T) {
	networks, err := TrustedNetworks("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	h := Health{RPM: 1, TrustedProxies: networks}
	req := httptest.NewRequest("GET", "/health", nil)
	req.RemoteAddr = "10.0.0.3:4321"
	req.Header.Set("X-Forwarded-For", "192.0.2.27, 10.1.1.1")
	ip := h.ClientIP(req)
	if ip != "192.0.2.27" {
		t.Fatal(ip)
	}
	req.Header.Set("X-Forwarded-For", "bad-hop")
	if result := h.ClientIP(req); result != "10.0.0.3" {
		t.Fatal(result)
	}
	now := time.Now()
	if !h.allow(ip, now) || h.allow(ip, now.Add(time.Minute)) || !h.allow(ip, now.Add(time.Minute+time.Millisecond)) {
		t.Fatal("wrong sliding window boundary")
	}
	h.allow("new", now.Add(8*time.Minute))
	if _, ok := h.windows[ip]; ok {
		t.Fatal("idle address retained")
	}
}

func checkHealthResponse(t *testing.T, h *Health, path string, status int, body string) {
	t.Helper()
	mux := http.NewServeMux()
	h.Routes(mux)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if path == "/internal/model_health" {
		req.Header.Set("Authorization", "Bearer "+h.Secret)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var got, want any
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if rec.Code != status || !reflect.DeepEqual(got, want) {
		t.Errorf("%s returned %d %s, want %d %s", path, rec.Code, rec.Body, status, body)
	}
}

func TestPublicHealthBuildVersion(t *testing.T) {
	model := "local-model"
	r := NewRegistry(time.Minute)
	r.sessions[1] = &session{Snapshot: Snapshot{Heartbeat: time.Now(), Capabilities: []string{model}}}
	h := Health{Registry: r, Inventory: catalogRows{d: []Deployment{{1, true, &model}}}}
	t.Setenv("LOGOS_VERSION", "")
	checkHealthResponse(t, &h, "/health", 200, `{"status":"UP","local_models":"UP","cloud_models":"DOWN"}`)

	t.Setenv("LOGOS_VERSION", "v1.2.3")
	checkHealthResponse(t, &h, "/health", 200, `{"version":"v1.2.3","status":"UP","local_models":"UP","cloud_models":"DOWN"}`)
	delete(r.sessions, 1)
	h.Inventory = catalogRows{d: []Deployment{{1, true, &model}, {2, false, &model}}}
	h.Cloud = func(context.Context) ([]gatewayclient.ProviderHealth, error) {
		return []gatewayclient.ProviderHealth{{Name: "cloud-fixture", State: "up"}}, nil
	}
	checkHealthResponse(t, &h, "/health", 503, `{
		"version":"v1.2.3","status":"DEGRADED","local_models":"DOWN","cloud_models":"UP",
		"cloud_providers_total":1,"cloud_providers_down":0,
		"detail":"No local provider with a capable model is online. Cloud models may still be served."
	}`)

	t.Setenv("LOGOS_VERSION", "0123456789abcdef0123456789abcdef01234567")
	h.Inventory = catalogRows{err: errors.New("private database error")}
	checkHealthResponse(t, &h, "/health", 503, `{
		"version":"0123456789abcdef0123456789abcdef01234567","status":"DOWN","local_models":"DOWN","cloud_models":"DOWN",
		"detail":"No local provider with a capable model is online. No cloud models are configured."
	}`)
}

func TestHealthCloudBreakdown(t *testing.T) {
	t.Setenv("LOGOS_VERSION", "")
	local, remote := "local-model", "remote-model"
	r := NewRegistry(time.Minute)
	r.sessions[1] = &session{Snapshot: Snapshot{Heartbeat: time.Now(), Capabilities: []string{local}}}
	h := Health{Registry: r, Inventory: catalogRows{d: []Deployment{{1, true, &local}, {2, false, &remote}}}}
	providers := []gatewayclient.ProviderHealth{{Name: "first", State: "up"}, {Name: "second", State: "up"}}
	h.Cloud = func(context.Context) ([]gatewayclient.ProviderHealth, error) { return providers, nil }

	const allUp = `{"status":"UP","local_models":"UP","cloud_models":"UP","cloud_providers_total":2,"cloud_providers_down":0}`
	checkHealthResponse(t, &h, "/health", 200, allUp)
	providers[1].State = "unknown"
	checkHealthResponse(t, &h, "/health", 200, allUp)
	providers[1].State = "down"
	checkHealthResponse(t, &h, "/health", 503, `{
		"status":"DEGRADED","local_models":"UP","cloud_models":"DEGRADED",
		"cloud_providers_total":2,"cloud_providers_down":1,"detail":"Some cloud providers are failing."
	}`)
	providers[0].State = "down"
	checkHealthResponse(t, &h, "/health", 503, `{
		"status":"DEGRADED","local_models":"UP","cloud_models":"DOWN",
		"cloud_providers_total":2,"cloud_providers_down":2,"detail":"Every cloud provider is failing."
	}`)
	delete(r.sessions, 1)
	checkHealthResponse(t, &h, "/health", 503, `{
		"status":"DOWN","local_models":"DOWN","cloud_models":"DOWN","cloud_providers_total":2,"cloud_providers_down":2,
		"detail":"No local provider with a capable model is online. Every cloud provider is failing."
	}`)
}

func TestHealthGatewayUnavailable(t *testing.T) {
	t.Setenv("LOGOS_VERSION", "")
	model := "shared-model"
	r := NewRegistry(time.Minute)
	h := Health{Registry: r, Inventory: catalogRows{d: []Deployment{{1, true, &model}, {2, false, &model}}}}
	h.Cloud = func(context.Context) ([]gatewayclient.ProviderHealth, error) {
		return nil, errors.New("private upstream error")
	}
	checkHealthResponse(t, &h, "/health", 503, `{
		"status":"DOWN","local_models":"DOWN","cloud_models":"DOWN",
		"detail":"No local provider with a capable model is online. Cloud provider health is unavailable."
	}`)
	r.sessions[1] = &session{Snapshot: Snapshot{Heartbeat: time.Now(), Capabilities: []string{model}}}
	checkHealthResponse(t, &h, "/health", 503, `{
		"status":"DEGRADED","local_models":"UP","cloud_models":"DOWN","detail":"Cloud provider health is unavailable."
	}`)
}

func TestInternalModelHealthBreakdown(t *testing.T) {
	t.Setenv("LOGOS_VERSION", "v1.2.3")
	a, b, c, d, e, f := "a", "b", "c", "d", "e", "f"
	r := NewRegistry(time.Minute)
	h := Health{Registry: r, Secret: "test-secret", Inventory: catalogRows{d: []Deployment{
		{4, false, &d}, {1, true, &f}, {1, true, &b}, {1, true, &c},
		{3, true, &e}, {1, true, &a}, {2, true, &a}, {4, false, &a},
	}}}
	r.sessions[1] = &session{Snapshot: Snapshot{
		Heartbeat: time.Now(), Capabilities: []string{a, b, c},
		Runtime: map[string]json.RawMessage{
			"lanes": json.RawMessage(`[{"model":"a","runtime_state":"loaded"},{"model":"b","runtime_state":"sleeping"}]`),
		},
	}}
	r.sessions[2] = &session{Snapshot: Snapshot{Heartbeat: time.Now().Add(-time.Hour), Capabilities: []string{a}}}
	r.sessions[3] = &session{Snapshot: Snapshot{
		Heartbeat: time.Now(), Capabilities: []string{e},
		Runtime: map[string]json.RawMessage{
			"lanes":       json.RawMessage(`[{"model":"e","runtime_state":"loaded"}]`),
			"node_health": json.RawMessage(`{"healthy":false,"reason_code":"gpu-error"}`),
		},
	}}
	checkHealthResponse(t, &h, "/internal/model_health", 200, `{"models":[
		{"name":"a","status":"UP"},{"name":"b","status":"UP"},{"name":"c","status":"DEGRADED"},
		{"name":"d","status":"UP"},{"name":"e","status":"DEGRADED"},{"name":"f","status":"DOWN"}
	]}`)
	delete(r.sessions, 1)
	delete(r.sessions, 3)
	h.Inventory = catalogRows{d: []Deployment{{4, false, &d}, {2, true, &a}}}
	checkHealthResponse(t, &h, "/internal/model_health", 503, `{"models":[{"name":"a","status":"DOWN"},{"name":"d","status":"UP"}]}`)
	h.Inventory = catalogRows{err: errors.New("unavailable")}
	checkHealthResponse(t, &h, "/internal/model_health", 503, `{"models":[]}`)
}

func TestHealthLegacyLocalDeployment(t *testing.T) {
	t.Setenv("LOGOS_VERSION", "")
	db, _ := testdb.Open(t)
	_, err := db.Exec(`
		CREATE TABLE providers (id bigint, provider_type text);
		CREATE TABLE models (id bigint, name text);
		CREATE TABLE model_provider (provider_id bigint, model_id bigint);
		CREATE TABLE logosnode_provider_keys (provider_id bigint);
		INSERT INTO providers VALUES (1,'logosnode'), (2,'node');
		INSERT INTO logosnode_provider_keys VALUES (1);
		INSERT INTO models VALUES (1,'current'), (2,'legacy');
		INSERT INTO model_provider VALUES (1,1), (2,2);`)
	if err != nil {
		t.Fatal(err)
	}
	h := Health{Registry: NewRegistry(time.Minute), Inventory: Postgres{DB: db}, Secret: "test-secret"}
	h.Cloud = func(context.Context) ([]gatewayclient.ProviderHealth, error) {
		t.Fatal("local deployments triggered a gateway lookup")
		return nil, nil
	}
	checkHealthResponse(t, &h, "/health", 503, `{
		"status":"DOWN","local_models":"DOWN","cloud_models":"DOWN",
		"detail":"No local provider with a capable model is online. No cloud models are configured."
	}`)
	checkHealthResponse(t, &h, "/internal/model_health", 503, `{"models":[
		{"name":"current","status":"DOWN"},{"name":"legacy","status":"DOWN"}
	]}`)
}
