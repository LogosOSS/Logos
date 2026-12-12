package worker

import (
	"context"
	"encoding/json"
	"errors"
	"logos.local/orchestrator/gatewayclient"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type catalogRows struct {
	d   []Deployment
	err error
}

func (c catalogRows) Deployments(context.Context) ([]Deployment, error) { return c.d, c.err }
func TestHealthReportsAndPermission(t *testing.T) {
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
	if !strings.Contains(got, `{"name":"local","status":"UP"}`) || !strings.Contains(got, `{"name":"shared","status":"UP"}`) {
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
	call("/health", "", 429)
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
