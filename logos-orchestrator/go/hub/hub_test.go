package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLicenseReadUsesOneRevisionAndProtectsCredentials(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("credential reached storage")
		}
		fmt.Fprint(w, "terms")
	}))
	defer cdn.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("Hub credential missing")
		}
		switch r.URL.Path {
		case "/api/models/org/demo":
			fmt.Fprint(w, `{"cardData":{"license":["MIT","Apache-2.0"]}}`)
		case "/api/models/org/demo/tree/main":
			http.NotFound(w, r)
		case "/api/models/org/demo/tree/master":
			fmt.Fprint(w, `[{"type":"file","path":"COPYING"},{"type":"file","path":"LICENSE.md"},{"type":"file","path":"USE_POLICY.md"}]`)
		case "/org/demo/resolve/master/LICENSE.md", "/org/demo/resolve/master/USE_POLICY.md":
			http.Redirect(w, r, cdn.URL, http.StatusFound)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer hub.Close()
	a := API{Endpoint: hub.URL, Token: "test", Secret: "service", Timeout: time.Second}
	mux := http.NewServeMux()
	a.Routes(mux)
	call := func(secret string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/internal/hf_license", strings.NewReader(`{"hf_repo_id":" org/demo "}`))
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := call("wrong"); w.Code != 401 {
		t.Fatal(w.Code)
	}
	w := call("service")
	var l license
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &l) != nil || l.Error != nil || l.ID == nil || *l.ID != "MIT OR Apache-2.0" || l.File == nil || *l.File != "LICENSE.md" || l.Text == nil || *l.Text != "terms" || l.PolicyText == nil || *l.PolicyText != "terms" {
		t.Fatal(w.Body.String())
	}
}

func TestHubUsesConfiguredTimeout(t *testing.T) {
	t.Setenv("LOGOS_HF_REACHABILITY_TIMEOUT_S", "3")
	if got := FromEnvironment("service").Timeout; got != 3*time.Second {
		t.Fatal(got)
	}
}

func TestRepositoryAccessErrors(t *testing.T) {
	for _, test := range []struct {
		id                  string
		status              int
		code, reason, state string
	}{
		{"bad//repo id", 200, "", "invalid-repo-id", "rejected"},
		{"org/model", 403, "GatedRepo", "model-gated", "rejected"},
		{"org/model", 401, "", "model-not-found-or-unauthorized", "rejected"},
		{"org/model", 401, "RepoNotFound", "model-not-found-or-unauthorized", "rejected"},
		{"org/model", 404, "RepoNotFound", "model-not-found-or-unauthorized", "rejected"},
		{"org/model", 502, "", "", "unknown"},
		{"org/model", 200, "", "", "reachable"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/models/org/model/auth-check" && r.URL.Path != "/api/models/org/model" {
				t.Error(r.URL.Path)
			}
			w.Header().Set("X-Error-Code", test.code)
			w.WriteHeader(test.status)
		}))
		a := API{Endpoint: s.URL, Timeout: time.Second}
		got := a.reachability(t.Context(), test.id)
		if got["status"] != test.state || test.reason != "" && got["reason_code"] != test.reason {
			t.Errorf("reachability for HTTP %d (%s): %v", test.status, test.code, got)
		}
		if test.state != "reachable" {
			l := a.license(t.Context(), test.id)
			if l.Error == nil || *l.Error != got["detail"] || l.ID != nil || l.Text != nil {
				t.Errorf("unexpected license verdict for HTTP %d (%s): %+v", test.status, test.code, l)
			}
		}
		s.Close()
	}
}

func TestUnstorableLicenses(t *testing.T) {
	for _, bad := range []string{"a\x00b", strings.Repeat("x", fileLimit+1)} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/models/org/demo":
				fmt.Fprint(w, `{"cardData":{"license":"MIT"}}`)
			case "/api/models/org/demo/tree/main":
				fmt.Fprint(w, `[{"type":"file","path":"LICENSE"}]`)
			default:
				fmt.Fprint(w, bad)
			}
		}))
		l := (API{Endpoint: s.URL, Timeout: time.Second}).license(t.Context(), "org/demo")
		s.Close()
		if l.Error == nil || l.ID != nil || l.Text != nil {
			t.Fatal("failed fetch retained partial license")
		}
	}
}
