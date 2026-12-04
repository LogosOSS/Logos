package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"regexp"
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

func TestCorePublicDocumentationPinsExternalAssets(t *testing.T) {
	assets := regexp.MustCompile(`<[^>]+(?:src="https://|rel="stylesheet")[^>]*>`)
	version := regexp.MustCompile(`@[0-9]+\.[0-9]+\.[0-9]+/`)
	integrity := regexp.MustCompile(`integrity="sha384-([A-Za-z0-9+/=]+)"`)
	api := setup(t, fixtureStore{}, "/unused")
	for path, want := range map[string]int{"/docs": 2, "/redoc": 1, "/docs/oauth2-redirect": 0} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		links := assets.FindAllString(w.Body.String(), -1)
		if w.Code != 200 || len(links) != want {
			t.Fatalf("%s exposed %d external scripts/styles, wanted %d: status %d", path, len(links), want, w.Code)
		}
		for _, tag := range links {
			digest := integrity.FindStringSubmatch(tag)
			if !version.MatchString(tag) || len(digest) != 2 || !strings.Contains(tag, `crossorigin="anonymous"`) {
				t.Fatalf("%s contains an unpinned asset: %s", path, tag)
			}
			hash, err := base64.StdEncoding.DecodeString(digest[1])
			if err != nil || len(hash) != 48 {
				t.Fatalf("%s contains an invalid SHA-384 digest: %s", path, tag)
			}
		}
	}
}

func TestDocumentLinksResolveBehindTheProductionPrefix(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	for _, test := range []struct{ path, tag, want string }{
		{"/docs", `url: '([^']+)'`, "/openapi.json"},
		{"/docs", `oauth2RedirectUrl: new URL\('([^']+)'`, "/docs/oauth2-redirect"},
		{"/redoc", `spec-url="([^"]+)"`, "/openapi.json"},
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", test.path, nil))
		match := regexp.MustCompile(test.tag).FindStringSubmatch(w.Body.String())
		if len(match) != 2 {
			t.Fatalf("%s lacks %s", test.path, test.tag)
		}
		for _, prefix := range []string{"", "/api/agent"} {
			document := url.URL{Scheme: "https", Host: "docs.example", Path: prefix + test.path}
			target, err := document.Parse(match[1])
			if err != nil || target.Scheme != document.Scheme || target.Host != document.Host || target.Path != prefix+test.want {
				t.Fatalf("%s resolves %s to %v: %v", document.String(), match[1], target, err)
			}
		}
	}
}
