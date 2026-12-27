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
		case "record_reply_attempt", "add_event", "abandon_reply", "update_session", "record_session_activity", "update_session_usage":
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
func TestRequestedReview(t *testing.T) {
	sha := strings.Repeat("b", 40)
	const valid = `[{"path":" app.go ","line":2,"body":" Fix missing check "}]`
	for _, tc := range []struct {
		name, answer, findings, state, want string
	}{
		{"approval", " accepted ", "", "open", "APPROVE"},
		{"empty list", "Accepted", "[]", "open", "APPROVE"},
		{"inline", "Rejected", valid, "open", "REQUEST_CHANGES"},
		{"unplaced", "Rejected", valid, "open", "REQUEST_CHANGES"},
		{"failed", "Accepted", "", "failed", "abandon_reply"},
		{"closed", "Accepted", "", "closed", "abandon_reply"},
		{"wrong target", "Accepted", "", "malformed", "abandon_reply"},
		{"duplicate", "Accepted", "", "delivered", "delivered"},
		{"outdated", "Accepted", "", "moved", "retry_session"},
		{"missing commit", "Accepted", "", "unknown", "retry_session"},
		{"summary", "Looks good", "", "open", "retry_session"},
		{"inconsistent", "Accepted", valid, "open", "retry_session"},
		{"empty rejection", "Rejected", "[]", "open", "retry_session"},
		{"corrupt", "Accepted", "null", "open", "retry_session"},
		{"empty file", "Accepted", " ", "open", "retry_session"},
		{"invalid line", "Rejected", `[{"path":"app.go","line":true,"body":"fix"}]`, "open", "retry_session"},
		{"no path", "Rejected", `[{"line":1,"body":"fix"}]`, "open", "retry_session"},
		{"too long", "Rejected", `[{"path":"app.go","line":1,"body":"` + strings.Repeat("ü", 501) + `"}]`, "open", "retry_session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := followupFixture(t, record{"id": 8, "repo_slug": "example/project", "trigger_ref": "pr-3-review-request", "trigger_kind": "review-request", "reply_target": "issue:3", "status": "succeeded", "model": "tiny"})
			if tc.state == "failed" {
				f.row["status"] = "failed"
			}
			if tc.state == "malformed" {
				f.row["reply_target"] = "issue:3:42"
			}
			if tc.state != "unknown" {
				f.file(t, true, "reviewed-sha", sha)
			}
			f.file(t, false, "reply.md", tc.answer)
			if tc.findings != "" {
				f.file(t, false, "review-comments.json", tc.findings)
			}
			posts := 0
			f.s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				const path = "/repos/example/project/pulls/3"
				if req.Method == http.MethodGet && req.URL.Path == path+"/reviews" {
					if tc.state == "delivered" {
						return response(200, []ghComment{{Body: "<!-- logos answer 8 -->", User: ghUser{Login: "Bot"}}}), nil
					}
					return response(200, []any{}), nil
				}
				if req.Method == http.MethodGet && req.URL.Path == path {
					head, state := sha, "open"
					if tc.state == "closed" {
						state = "closed"
					}
					if tc.state == "moved" {
						head = strings.Repeat("c", 40)
					}
					return response(200, record{"state": state, "head": record{"sha": head}}), nil
				}
				if req.Method != http.MethodPost || req.URL.Path != path+"/reviews" || tc.want != "APPROVE" && tc.want != "REQUEST_CHANGES" {
					t.Fatal(req.Method, req.URL)
				}
				posts++
				var payload record
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					return nil, err
				}
				body := stringAt(payload, "body")
				if payload["commit_id"] != sha || payload["event"] != tc.want || !strings.Contains(body, "<!-- logos answer 8 -->") {
					t.Fatal(payload)
				}
				if tc.want == "APPROVE" {
					if payload["comments"] != nil || !strings.HasPrefix(body, "Accepted\n\n") {
						t.Fatal(payload)
					}
				} else if posts == 1 {
					notes := payload["comments"].([]any)
					n := notes[0].(map[string]any)
					if len(notes) != 1 || n["path"] != "app.go" || n["side"] != "RIGHT" || n["line"] != float64(2) || !strings.HasPrefix(n["body"].(string), "Fix missing check\n\n") {
						t.Fatal(payload)
					}
					if tc.name == "unplaced" {
						return response(422, nil), nil
					}
				} else if payload["comments"] != nil || !strings.Contains(body, "app.go:2") || !strings.Contains(body, "Fix missing check") {
					t.Fatal(payload)
				}
				return response(201, record{"html_url": "https://example.invalid/pr"}), nil
			})
			if err := f.s.deliver(t.Context(), 8); err != nil {
				t.Fatal(err)
			}
			switch tc.want {
			case "retry_session", "abandon_reply":
				if posts != 0 || len(f.writes[tc.want]) != 1 || f.row["reply_posted_at"] != nil {
					t.Fatal(posts, f.writes)
				}
				if tc.want == "retry_session" && !strings.Contains(stringAt(f.writes[tc.want][0], "note"), "Accepted") {
					t.Fatal(f.writes)
				}
			default:
				expected := 1
				if tc.name == "unplaced" {
					expected = 2
				}
				if tc.state == "delivered" {
					expected = 0
				}
				if posts != expected || f.row["reply_posted_at"] == nil {
					t.Fatal(posts, f.writes)
				}
			}
		})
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

func TestLinkedPublicationUsesVerifiedForkAndAssignedOpenIssues(t *testing.T) {
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "fixture")
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "fixture")
	t.Setenv("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/")
	f := followupFixture(t, record{"id": 42, "repo_slug": "example/project", "trigger_ref": "repo:example/project:issue-8", "trigger_kind": "issue", "open_pull_request": true})
	f.file(t, false, "closes.txt", "#8 9 10 11 12 9")
	calls := 0
	f.s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch strings.ToLower(req.URL.Path) {
		case "/repos/example/project":
			return response(200, record{"full_name": "example/project", "permissions": record{"push": false}}), nil
		case "/repos/bot/project":
			return response(200, record{"fork": true, "full_name": "Bot/project", "parent": record{"full_name": "example/project"}}), nil
		}
		calls++
		issue := record{"state": "open", "assignees": []record{{"login": "bot"}}}
		switch filepath.Base(req.URL.Path) {
		case "8", "9":
		case "10":
			issue["pull_request"] = record{}
		case "11":
			issue["state"] = "closed"
		case "12":
			issue["assignees"] = nil
		default:
			t.Fatal(req.URL.Path)
		}
		return response(200, issue), nil
	})
	vars := map[string]string{}
	if err := f.s.repoCheckout(t.Context(), f.row, "feature", "logos/agent/base", nil, vars); err != nil {
		t.Fatal(err)
	}
	if vars["LOGOS_SESSION_BASE_ON_FORK"] != "1" || !strings.EqualFold(vars["LOGOS_PUSH_REPO_URL"], "https://github.com/bot/project.git") || len(f.writes["update_session"]) != 1 {
		t.Fatal(vars)
	}
	dir := filepath.Join(f.s.w.cfg.artifacts, "42")
	if err := f.s.refreshPublication(t.Context(), f.row, dir, vars); err != nil {
		t.Fatal(err)
	}
	if calls != 5 || vars["LOGOS_SESSION_CLOSES"] != "8,9" || vars["LOGOS_SESSION_SUBJECT"] != "Work on issue #8" {
		t.Fatal(calls, vars)
	}
	f.row["open_pull_request"] = false
	for ref, want := range map[string]string{"thread-4": "Answer the question on #4", "pr-4-review-6": "Address the review on #4", "pr-4": "Carry on with pull request #4"} {
		f.row["trigger_ref"] = ref
		if err := f.s.refreshPublication(t.Context(), f.row, dir, vars); err != nil || vars["LOGOS_SESSION_SUBJECT"] != want || vars["LOGOS_SESSION_CLOSES"] != "" || calls != 5 {
			t.Fatal(ref, vars, err)
		}
	}
}
