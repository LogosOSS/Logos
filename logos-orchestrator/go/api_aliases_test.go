package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"logos.local/orchestrator/apidocs"
	"logos.local/orchestrator/protocols"
)

func TestPublicAPIAliases(t *testing.T) {
	for _, enabled := range []string{"false", "true"} {
		mux := http.NewServeMux()
		if err := apidocs.Routes(mux, enabled, "localhost"); err != nil {
			t.Fatal(err)
		}
		mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
			if r.RequestURI != "/health?x=a%2Fb&x=two" || r.URL.RawQuery != "x=a%2Fb&x=two" || r.Header.Get("X-Request-ID") != "fixture" {
				t.Errorf("health request changed: %s", r.RequestURI)
			}
			w.WriteHeader(200)
		})
		handler := publicAPIAliases(protocols.CanonicalPublicPaths(mux))
		for _, path := range []string{"/health?x=a%2Fb&x=two", "/docs", "/redoc", "/openapi.json", "/docs/oauth2-redirect"} {
			want := 200
			if enabled == "false" && !strings.HasPrefix(path, "/health?") {
				want = 404
			}
			for _, prefix := range []string{"", "/api"} {
				target := prefix + path
				r := httptest.NewRequest("GET", target, nil)
				r.Header.Set("X-Request-ID", "fixture")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				if rec.Code != want || r.RequestURI != target {
					t.Errorf("docs=%s %s: got %d, want %d", enabled, target, rec.Code, want)
				}
			}
		}
	}
}

func TestPublicAPIAliasesRejectOtherRoutes(t *testing.T) {
	// Any request reaching the downstream handler is a failure, even if its
	// real handler would authenticate or redirect it.
	handler := publicAPIAliases(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, path := range []string{"/apidocs", "/v1/models", "/logosdb/providers/logosnode/session", "/internal/live_streams"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNoContent {
			t.Errorf("unprefixed path %s changed", path)
		}
	}
	for method, want := range map[string]int{"HEAD": http.StatusNoContent, "POST": http.StatusNotFound, "DELETE": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "/api/health", nil))
		if rec.Code != want {
			t.Errorf("%s /api/health: got %d", method, rec.Code)
		}
	}
	for _, path := range []string{
		"/api", "/api/", "/api/metrics", "/api/livez", "/api/internal/live_streams",
		"/api/internal/agent_credentials", "/api/logosdb/scheduler_state", "/api/logosdb/providers/logosnode/session",
		"/api/v1/chat/completions", "/api/openai/models", "/api/jobs/42", "/api/api/health",
		"/api/health/", "/api/healthcheck", "/api//health", "/api/../health", "/api/docs/../internal/perf_trace",
		"/api/%68ealth", "/api%2Fhealth", "/api/%2e%2e/internal", "/api/health%3f", "/api/health%5c",
	} {
		for _, method := range []string{"GET", "POST"} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s: got %d", method, path, rec.Code)
			}
		}
	}
}
