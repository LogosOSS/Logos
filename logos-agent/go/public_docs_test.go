package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCorePublicDocumentationAndMountedRedirects(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "false")
	for path := range documentPaths {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			w := httptest.NewRecorder()
			api.ServeHTTP(w, httptest.NewRequest(method, path, nil))
			if method == "POST" {
				if w.Code != 405 {
					t.Fatal(path, w.Code)
				}
				continue
			}
			if w.Code != 200 || method == "HEAD" && w.Body.Len() != 0 || w.Header().Get("Content-Length") == "" {
				t.Fatal(method, path, w.Code)
			}
			if method == "GET" && path == "/openapi.json" {
				var spec struct{ Paths map[string]any }
				if json.Unmarshal(w.Body.Bytes(), &spec) != nil || len(spec.Paths) < 35 || spec.Paths["/sessions"] == nil {
					t.Fatal("missing API schema")
				}
			}
		}
	}
	for path, target := range map[string]string{"/health/": "../health", "/sessions/7/?after=2": "../7?after=2", "/sessions/7///": "../../../7", "/docs/": "../docs", "/unknown/": "", "//outside.example/": "", "/worker/v1/model/local/v1/foo/": ""} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "untrusted.example"
		api.ServeHTTP(w, r)
		if w.Header().Get("Location") != target || target != "" && w.Code != 307 || strings.Contains(w.Header().Get("Location"), r.Host) {
			t.Fatal(path, w.Code, w.Header())
		}
	}
}
