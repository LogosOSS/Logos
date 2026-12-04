package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestLinkedJobNeedsMatchingRepositoryAndRejectsUnknownWork(t *testing.T) {
	base := record{"no_push": true, "team_repository_id": 1, "repo_slug": "example/project", "repo_url": "https://github.com/example/project.git", "screenshot_paths": []any{"/test"}}
	if !supportedJob(base) {
		t.Fatal("valid linked session refused")
	}
	for _, bad := range []string{"https://example.invalid/project", "https://github.com/other/project.git", "https://github.com:8443/example/project.git", "file:///tmp/project", "https://github.com@example.invalid/example/project.git"} {
		base["repo_url"] = bad
		if validLinkedURL(bad, stringAt(base, "repo_slug")) {
			t.Fatal("accepted", bad)
		}
	}
	for _, s := range []string{"git@github.com:example/project.git", "ssh://git@github.com/example/project"} {
		base["repo_url"] = s
		if !validLinkedURL(s, stringAt(base, "repo_slug")) {
			t.Fatal("refused", s)
		}
	}
	base["trigger_kind"] = "unknown"
	if supportedJob(base) {
		t.Fatal("triggered work was admitted")
	}
}

func TestIssueBrokerHonorsLivePermissionsAndPendingWrite(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	art := filepath.Join(root, "art")
	requests := filepath.Join(art, "1", "github-requests")
	if err := os.MkdirAll(requests, 0755); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(root, "key")
	os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600)
	u, _ := url.Parse("https://core.invalid/api")
	allow := false
	core := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "sandbox_permissions":
			return response(200, record{"agent_may_comment": allow}), nil
		case "add_event":
			return response(200, nil), nil
		default:
			t.Fatal(req.URL)
			return nil, errors.New("unexpected Core request")
		}
	})}}
	s := newSessionManager(&worker{cfg: config{state: state, artifacts: art}, core: core})
	posts, reads := 0, 0
	s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" || !strings.HasPrefix(req.URL.Path, "/repos/example/project/issues") {
			t.Fatal(req.URL)
		}
		if req.Method == "POST" {
			raw, _ := io.ReadAll(req.Body)
			var body struct{ Body string }
			if json.Unmarshal(raw, &body) != nil || strings.Contains(body.Body, "@someone") || !strings.Contains(body.Body, "<sub>🤖") || !strings.Contains(body.Body, "model `test`") {
				t.Fatalf("invalid public comment: %s", raw)
			}
			posts++
			return response(201, record{"html_url": "https://github.com/example/project/issues/2#fixture"}), nil
		}
		reads++
		if req.URL.Path == "/repos/example/project/issues/2" {
			return response(200, record{"number": 2, "title": "fixture", "body": "hello", "user": record{"login": "maintainer"}}), nil
		}
		if strings.HasSuffix(req.URL.Path, "/comments") {
			return response(200, []record{{"body": "reply", "user": record{"login": "maintainer"}}}), nil
		}
		if req.URL.Query().Get("labels") != "good first issue" {
			t.Fatal(req.URL)
		}
		return response(200, []record{{"number": 2, "title": "fixture"}}), nil
	})
	write := func(name, b string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(requests, name+".json"), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	get := func(name string) record {
		t.Helper()
		r, err := readDoc(filepath.Join(state, "1", "github"), name+".json", 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	row := record{"id": 1, "team_repository_id": 42, "repo_slug": "example/project", "model": "test", "no_push": true}
	comment := `{"action":"comment","number":2,"body":"Hello @someone"}`
	write("a", comment)
	write("b", `{"action":"issue","number":2}`)
	write("c", `{"action":"issues","labels":["good first issue"]}`)
	if err := s.serveRequests(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	if get("a")["ok"] != false || get("b")["ok"] != true || get("c")["ok"] != true || posts != 0 || reads != 3 {
		t.Fatal(posts, reads)
	}
	allow = true
	write("d", comment)
	if err := s.serveRequests(t.Context(), row); err != nil || get("d")["ok"] != false || posts != 0 {
		t.Fatal("private session commented", err, posts)
	}
	row["no_push"] = false
	write("e", comment)
	if err := s.serveRequests(t.Context(), row); err != nil || get("e")["ok"] != true || posts != 1 {
		t.Fatal(err, posts)
	}
	write("f", comment)
	os.WriteFile(filepath.Join(state, "1", "github", "f.json.pending"), []byte("{}"), 0600)
	if err := s.serveRequests(t.Context(), row); err != nil || get("f")["ok"] != false || posts != 1 {
		t.Fatal("repeated interrupted post", err, posts)
	}
	write("g", `{"action":"issues","repo":"other/project"}`)
	if err := s.serveRequests(t.Context(), row); err != nil || get("g")["action"] != "invalid" {
		t.Fatal(err, get("g"))
	}
}
func TestForkMustBeOwnedByExpectedAccountAndMatchUpstream(t *testing.T) {
	calls := []string{}
	parent := "example/project"
	g := gitHub{client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Path)
		if strings.Contains(req.URL.Path, "/bot/") {
			return response(200, record{"fork": true, "full_name": "bot/project", "parent": record{"full_name": parent}}), nil
		}
		return response(200, record{"full_name": "example/project", "permissions": record{"push": false}}), nil
	})}}
	fork, err := g.pushTarget(t.Context(), "example/project", "bot")
	if err != nil || fork != "bot/project" || len(calls) != 2 {
		t.Fatal(fork, err, calls)
	}
	parent = "other/project"
	if _, err := g.pushTarget(t.Context(), "example/project", "bot"); err == nil {
		t.Fatal("accepted unrelated fork")
	}
}
func TestAttachmentReadsOnlyApprovedOriginsAndStripsTokenOnStorageRedirect(t *testing.T) {
	raw := "https://github.com/user-attachments/assets/ID"
	list := attachmentURLs("![bad](https://other.invalid/img) ![ok](" + raw + ") " + raw)
	if !slices.Equal(list, []string{raw}) {
		t.Fatal(list)
	}
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "fixture")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "github.com" {
			if req.Header.Get("Authorization") != "Bearer fixture" {
				t.Fatal("missing auth on GitHub")
			}
			res := response(302, nil)
			res.Header.Set("Location", "https://storage.example.invalid/fixture")
			res.Request = req
			return res, nil
		}
		if req.Header.Get("Authorization") != "" {
			t.Fatal("credential on storage redirect")
		}
		res := response(200, nil)
		res.Header.Set("Content-Type", "image/png")
		res.Body = io.NopCloser(strings.NewReader("image"))
		return res, nil
	})
	b, ext := fetchImage(context.Background(), client, raw)
	if ext != ".png" || string(b) != "image" {
		t.Fatal(ext, string(b))
	}
	for _, raw := range []string{"https://127.0.0.1/test", "http://example.invalid/test", "https://host.local/test", "https://[::1]/test", "https://100.64.0.1/test"} {
		u, _ := url.Parse(raw)
		if publicHost(u) {
			t.Fatal("accepted redirect", raw)
		}
	}
}

func TestCaptureRestrictsContainerToConfiguredPageAndArtifactMount(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOGOS_AGENT_DEV_BASE_URL", "https://dev.example.invalid")
	t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
	art := filepath.Join(root, "artifacts", "18")
	if err := os.MkdirAll(art, 0755); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(root, "core-key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://core.invalid/api")
	var images []string
	c := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		switch filepath.Base(req.URL.Path) {
		case "reserved_memory_mb":
			return response(200, 0), nil
		case "add_event":
			if args["kind"] != "screenshot" {
				t.Fatal(args)
			}
			images = append(images, args["payload"].(map[string]any)["name"].(string))
			return response(200, nil), nil
		}
		return nil, errors.New("unexpected Core request")
	})}}
	e := &engine{owner: "owner", http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
		switch path {
		case "volumes/artifacts":
			return response(200, record{"Name": "artifacts", "Mountpoint": filepath.Join(root, "daemon-artifacts")}), nil
		case "containers/create":
			var payload struct {
				Env, Entrypoint, Cmd []string
				HostConfig           struct {
					NetworkMode    string
					Binds, CapDrop []string
					ReadonlyRootfs bool
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			if !slices.Equal(payload.Entrypoint, []string{"node", "/usr/local/lib/screenshot.js"}) || !slices.Equal(payload.Cmd, []string{"https://dev.example.invalid/overview", "/artifacts/screenshots/01-overview.png"}) || !slices.Equal(payload.HostConfig.Binds, []string{filepath.Join(root, "daemon-artifacts", "18") + ":/artifacts"}) || !payload.HostConfig.ReadonlyRootfs || payload.HostConfig.NetworkMode != "helper" || !slices.Contains(payload.HostConfig.CapDrop, "ALL") || !slices.Equal(payload.Env, []string{"HOME=/tmp", "PLAYWRIGHT_BROWSERS_PATH=/opt/playwright"}) {
				t.Fatal(payload)
			}
			return response(201, record{"Id": "shot"}), nil
		case "containers/shot/start", "containers/shot":
			return response(204, nil), nil
		case "containers/shot/json":
			return response(200, record{"State": record{"Status": "exited", "ExitCode": 0}}), nil
		}
		return nil, errors.New("unexpected container operation")
	})}}
	s := newSessionManager(&worker{cfg: config{artifacts: filepath.Dir(art), artVolume: "artifacts", workspace: "fixture:local", egressNet: "helper", defaultMB: 128}, core: c, engine: e, budgetMB: 512})
	if err := s.capture(t.Context(), record{"id": 18, "screenshot_paths": []string{"//other.invalid", "/overview"}}); err != nil || !slices.Equal(images, []string{"01-overview.png"}) || s.held() != 0 {
		t.Fatal(err, images, s.held())
	}
	for _, p := range []string{"https://other.invalid", "//other.invalid", "/\\other.invalid", "/\r\nother"} {
		if _, err := screenshotPage("https://dev.example.invalid", p); err == nil {
			t.Fatal(p)
		}
	}
}

func TestWorkspaceRetirementPreservesOpenOrUnknownForkPullRequest(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, "core-key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://core.invalid/api")
	archives := 0
	c := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		if filepath.Base(req.URL.Path) != "archive_workspace" || args["expected_volume"] != "logos_agent_ws_example" || args["workspace_id"] != float64(8) {
			t.Fatalf("invalid retirement %v", args)
		}
		archives++
		return response(200, true), nil
	})}}
	s := newSessionManager(&worker{core: c})
	row := record{"id": 8, "base_branch": "feature", "volume_name": "logos_agent_ws_example", "repo_slug": "example/project", "push_repo_slug": "bot/project"}
	calls := 0
	s.github.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/repos/example/project/pulls" || req.URL.Query().Get("head") != "bot:feature" || req.URL.Query().Get("state") != "open" {
			t.Fatal(req.URL)
		}
		switch calls {
		case 1:
			return response(200, []record{{"number": 2}}), nil
		case 2:
			return response(503, nil), nil
		default:
			return response(200, []record{}), nil
		}
	})
	if err := s.handleMaintenance(t.Context(), "disposable_workspaces", row); err != nil || archives != 0 {
		t.Fatal(err, archives)
	}
	if err := s.handleMaintenance(t.Context(), "disposable_workspaces", row); err == nil || archives != 0 {
		t.Fatal(err, archives)
	}
	if err := s.handleMaintenance(t.Context(), "disposable_workspaces", row); err != nil || archives != 1 {
		t.Fatal(err, archives)
	}
}

func TestAdvisoryEvidenceAndPatchHaveDistinctAuthority(t *testing.T) {
	base := record{"trigger_kind": "security-analysis", "trigger_ref": "security:7:1", "repo_slug": "example/project", "repo_url": "https://github.com/example/project.git", "no_push": true}
	if !supportedJob(base) || repositoryFollowup(base) {
		t.Fatal("offline evidence profile")
	}
	for k, v := range (record{"no_push": false, "open_pull_request": true, "deploy_to_dev": true, "screenshot_paths": []string{"/test"}, "reply_target": "issue:4", "reaction_target": "issue:4", "repo_url": "https://example.invalid/repo"}) {
		row := maps.Clone(base)
		row[k] = v
		if supportedJob(row) {
			t.Fatalf("evidence allowed %s", k)
		}
	}
	patch := maps.Clone(base)
	patch["trigger_kind"] = "security-fix"
	patch["open_pull_request"] = true
	patch["no_push"] = false
	if !supportedJob(patch) || repositoryFollowup(patch) {
		t.Fatal("verified patch profile")
	}
	patch["open_pull_request"] = false
	if supportedJob(patch) {
		t.Fatal("patch without review")
	}
	delete(base, "repo_url")
	delete(base, "repo_slug")
	if supportedJob(base) {
		t.Fatal("incident assessment without a registered repository")
	}
	base["trigger_kind"] = "security-fleet"
	if !supportedJob(base) {
		t.Fatal("fleet-only local evidence refused")
	}
}
