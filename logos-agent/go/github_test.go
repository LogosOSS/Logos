package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type ghRoundTrip func(*http.Request) (*http.Response, error)

func (fn ghRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type githubSessionFixture struct{ fixtureStore }

func (githubSessionFixture) session(context.Context, int64) (sessionRef, error) {
	return sessionRef{PR: "https://github.com/owner/project/pull/42"}, nil
}
func TestGitHubIdentityAndFixedOriginPullState(t *testing.T) {
	api := setup(t, githubSessionFixture{}, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	t.Setenv("LOGOS_AGENT_GITHUB_LOGIN", "Agent")
	t.Setenv("LOGOS_AGENT_REPO_SLUG", "owner/project")
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "first")
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "second")
	login := "aGEnt"
	code := 200
	calls := 0
	api.github.client = &http.Client{Transport: ghRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.Method != "GET" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			t.Fatal(r.URL)
		}
		out := fmt.Sprintf(`{"login":%q}`, login)
		switch r.URL.Path {
		case "/user":
			if r.Header.Get("Authorization") != "Bearer first" && r.Header.Get("Authorization") != "Bearer second" {
				t.Fatal("identity token not bound")
			}
		case "/repos/owner/project/pulls/42":
			out = `{"number":42,"state":"closed","title":"A change","secret":"synthetic"}`
			if r.Header.Get("Authorization") != "Bearer first" {
				t.Fatal("unexpected reader token")
			}
		default:
			t.Fatal(r.URL.Path)
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(out))}, nil
	}), CheckRedirect: api.orchestrator.CheckRedirect}
	if err := api.github.verify(t.Context()); err != nil || calls != 2 || api.github.login != "aGEnt" {
		t.Fatal(calls, err)
	}
	login = "other"
	if err := api.github.verify(t.Context()); err == nil {
		t.Fatal("startup accepted another account")
	}
	code = 403
	if err := api.github.verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	code = 200
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("GET", "/sessions/7/pull-request", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "secret") || !strings.Contains(w.Body.String(), `"number":42`) {
		t.Fatal(w.Code, w.Body)
	}
	if value := api.github.pull(t.Context(), "https://example.invalid/a/pull/42/files"); value["number"] != 42.0 {
		t.Fatal(value)
	}
	before := calls
	if api.github.pull(t.Context(), "https://example.invalid/a/pull/anything") != nil || calls != before {
		t.Fatal("invalid number resulted in a request")
	}
	t.Setenv("LOGOS_AGENT_REPO_SLUG", "../user")
	if api.github.pull(t.Context(), "/pull/42") != nil || calls != before {
		t.Fatal("invalid repository selected")
	}
}
