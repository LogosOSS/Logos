package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type followFixture struct {
	s           *sessionManager
	row         record
	writes      map[string][]record
	attempts    int
	replacement *int
}

func followupFixture(t *testing.T, row record) *followFixture {
	t.Helper()
	root := t.TempDir()
	row["no_push"] = false
	row["team_repository_id"] = 42
	row["repo_url"] = "https://github.com/example/project.git"
	t.Setenv("LOGOS_AGENT_GITHUB_LOGIN", "Bot")
	key := filepath.Join(root, "core-key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://core.invalid/api")
	f := &followFixture{row: row, writes: map[string][]record{}}
	c := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		op := filepath.Base(req.URL.Path)
		switch op {
		case "get_session":
			return response(200, f.row), nil
		case "attempts_for_trigger":
			return response(200, f.attempts), nil
		case "retry_session":
			f.writes[op] = append(f.writes[op], args)
			return response(200, f.replacement), nil
		case "record_reply_attempt", "add_event", "abandon_reply", "update_session":
			f.writes[op] = append(f.writes[op], args)
			if op == "record_reply_attempt" && args["delivered"] == true {
				f.row["reply_posted_at"] = "now"
			}
			return response(200, nil), nil
		}
		return nil, fmt.Errorf("unexpected Core request: %s", op)
	})}}
	f.s = newSessionManager(&worker{cfg: config{artifacts: filepath.Join(root, "art"), state: filepath.Join(root, "state")}, core: c})
	f.s.github.verifiedLogin = "Bot"
	return f
}
func (f *followFixture) file(t *testing.T, state bool, file, body string) {
	t.Helper()
	root := f.s.w.cfg.artifacts
	if state {
		root = f.s.w.cfg.state
	}
	p := filepath.Join(root, strconv.FormatInt(idAt(f.row, "id"), 10), file)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}
func TestIssueDeliveryReconcilesEachChunkAfterLostConfirmation(t *testing.T) {
	f := followupFixture(t, record{"id": 32, "repo_slug": "example/project", "trigger_ref": "issue-5", "trigger_kind": "issue", "reply_target": "issue:5", "status": "succeeded", "model": "tiny"})
	body := strings.Repeat("a", 59998) + "\n" + strings.Repeat("ö", 700)
	f.file(t, false, "reply.md", body)
	comments := []ghComment{{Body: "<!-- logos answer 32 -->", User: ghUser{Login: "bot"}}}
	posted := []string{}
	f.s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" || req.URL.Path != "/repos/example/project/issues/5/comments" {
			t.Fatal(req.URL)
		}
		if req.Method == http.MethodGet {
			return response(200, comments), nil
		}
		var payload struct{ Body string }
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			return nil, err
		}
		posted = append(posted, payload.Body)
		comments = append(comments, ghComment{Body: payload.Body, User: ghUser{Login: "Bot"}})
		if len(posted) == 2 {
			return nil, errors.New("fixture response lost after write")
		}
		return response(201, record{"html_url": "https://github.com/example/project/issues/5#fixture"}), nil
	})
	if err := f.s.deliver(t.Context(), 32); err == nil {
		t.Fatal("lost response treated as delivered")
	}
	if len(posted) != 2 || !strings.Contains(posted[0], "<!-- logos answer 32 -->") || !strings.Contains(posted[1], "<!-- logos answer 32 chunk 1 -->") || f.row["reply_posted_at"] != nil {
		t.Fatal(len(posted), f.row)
	}
	if err := f.s.deliver(t.Context(), 32); err != nil {
		t.Fatal(err)
	}
	if len(posted) != 2 || f.row["reply_posted_at"] == nil || len(f.writes["record_reply_attempt"]) != 2 {
		t.Fatal(len(posted), f.writes)
	}
	if strings.Join(chunks(body), "") != body {
		t.Fatal("split answer changed")
	}
}
func TestChecksPreserveUnknownStateAndBoundRetry(t *testing.T) {
	f := followupFixture(t, record{"id": 17, "trigger_kind": "issue", "trigger_ref": "issue-8", "branch_name": "logos/agent/fix", "repo_slug": "example/project", "checks_sha": strings.Repeat("a", 40)})
	var runs []record
	f.s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/repos/example/project/commits/"+strings.Repeat("a", 40)+"/check-runs" {
			t.Fatal(req.URL)
		}
		return response(200, record{"check_runs": runs, "total_count": len(runs)}), nil
	})
	for _, caseRuns := range [][]record{nil, {{"status": "in_progress"}}} {
		runs = caseRuns
		if err := f.s.watchCheck(t.Context(), f.row); err != nil || len(f.writes) != 0 {
			t.Fatal(err, f.writes)
		}
	}
	runs = []record{{"name": "unit", "status": "completed", "conclusion": "failure", "html_url": "https://example.invalid/build"}}
	if err := f.s.watchCheck(t.Context(), f.row); err != nil || len(f.writes["update_session"]) != 0 || len(f.writes["retry_session"]) != 1 {
		t.Fatal(err, f.writes)
	}
	f.attempts = 3
	if err := f.s.watchCheck(t.Context(), f.row); err != nil || len(f.writes["update_session"]) != 1 || stringAt(f.writes["update_session"][0], "checks_watch") != "done" {
		t.Fatal(err, f.writes)
	}
	runs = []record{{"name": "unit", "status": "completed", "conclusion": "neutral"}}
	if err := f.s.watchCheck(t.Context(), f.row); err != nil || len(f.writes["retry_session"]) != 2 || len(f.writes["update_session"]) != 2 {
		t.Fatal(err, f.writes)
	}
}
func TestRequestedReviewUsesTrustedCommitAndFallsBackOnUnplacedLines(t *testing.T) {
	f := followupFixture(t, record{"id": 8, "repo_slug": "example/project", "trigger_ref": "pr-3-review-request", "trigger_kind": "review-request", "reply_target": "issue:3", "status": "succeeded", "model": "tiny"})
	sha := strings.Repeat("b", 40)
	f.file(t, true, "reviewed-sha", sha)
	f.file(t, false, "reply.md", "Summary")
	f.file(t, false, "review-comments.json", `[{"path":"app.go","line":2,"body":"Please rename"},{"body":"additional"}]`)
	var posts []string
	f.s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return response(200, []any{}), nil
		}
		var p record
		if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
			return nil, err
		}
		posts = append(posts, req.URL.Path)
		if strings.HasSuffix(req.URL.Path, "/reviews") {
			if p["commit_id"] != sha || p["event"] != "COMMENT" || !strings.Contains(stringAt(p, "body"), "additional") {
				t.Fatal(p)
			}
			return response(422, nil), nil
		}
		if !strings.Contains(stringAt(p, "body"), "app.go:2") || !strings.Contains(stringAt(p, "body"), "additional") || !strings.Contains(stringAt(p, "body"), "Summary") {
			t.Fatal(p)
		}
		return response(201, record{"html_url": "https://example.invalid/pr"}), nil
	})
	if err := f.s.deliver(t.Context(), 8); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(posts, []string{"/repos/example/project/pulls/3/reviews", "/repos/example/project/issues/3/comments"}) || f.row["reply_posted_at"] == nil {
		t.Fatal(posts, f.row)
	}
}

func TestReviewDeliveryResumesThreadAndReviewerActions(t *testing.T) {
	f := followupFixture(t, record{"id": 21, "repo_slug": "example/project", "trigger_ref": "repo:42:pr-3-review-7", "trigger_kind": "review", "reply_target": "issue:3", "status": "succeeded", "model": "tiny"})
	f.file(t, false, "reply.md", "The requested changes are complete.")
	f.file(t, false, "replies/61.md", "Added the test.")
	history := []string{}
	attempt := 0
	f.s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		p := req.URL.Path
		if req.URL.Host != "api.github.com" {
			t.Fatal(req.URL)
		}
		if p == "/graphql" {
			var payload struct {
				Query     string
				Variables record
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			page := record{"hasNextPage": false}
			switch payload.Query {
			case threadQuery:
				if payload.Variables["owner"] != "example" || payload.Variables["name"] != "project" {
					t.Fatal(payload)
				}
				return response(200, record{"data": record{"repository": record{"pullRequest": record{"reviewThreads": record{"pageInfo": page, "nodes": []record{{"id": "thread-1", "isResolved": false, "comments": record{"nodes": []any{}, "pageInfo": record{"hasNextPage": true, "endCursor": "more"}}}}}}}}}), nil
			case threadCommentsQuery:
				if payload.Variables["id"] != "thread-1" || payload.Variables["after"] != "more" {
					t.Fatal(payload)
				}
				return response(200, record{"data": record{"node": record{"comments": record{"pageInfo": page, "nodes": []record{{"databaseId": 61, "author": record{"login": "reviewer"}, "body": "Please add a test."}}}}}}), nil
			case resolveQuery:
				history = append(history, "resolve")
				return response(200, record{"data": record{"resolveReviewThread": record{"thread": record{"id": "thread-1"}}}}), nil
			}
			t.Fatal(payload.Query)
		}
		switch {
		case p == "/repos/example/project/pulls/3/reviews/7":
			return response(200, record{"user": record{"login": "reviewer"}}), nil
		case p == "/repos/example/project/pulls/3/reviews/7/comments":
			return response(200, []record{{"id": 61, "body": "Please add a test."}}), nil
		case p == "/repos/example/project/pulls/3/comments/61/replies":
			history = append(history, "inline")
			return response(201, record{"html_url": "https://example.invalid/thread/61"}), nil
		case p == "/repos/example/project/issues/3/comments" && req.Method == http.MethodGet:
			return response(200, []record{}), nil
		case p == "/repos/example/project/issues/3/comments":
			history = append(history, "summary")
			return response(201, record{"html_url": "https://example.invalid/summary"}), nil
		case p == "/repos/example/project/pulls/3/requested_reviewers":
			history = append(history, "request")
			attempt++
			if attempt == 1 {
				return response(503, nil), nil
			}
			return response(201, record{}), nil
		}
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, p)
	})
	if err := f.s.deliver(t.Context(), 21); err == nil || f.row["reply_posted_at"] != nil {
		t.Fatal(err, f.row)
	}
	if err := f.s.deliver(t.Context(), 21); err != nil || f.row["reply_posted_at"] == nil {
		t.Fatal(err, f.row)
	}
	if !slices.Equal(history, []string{"inline", "resolve", "summary", "request", "request"}) {
		t.Fatal(history)
	}
}
