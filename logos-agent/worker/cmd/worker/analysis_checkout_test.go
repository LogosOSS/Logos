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

func TestAnalysisKeyIsBoundOnlyDuringTrustedPinnedCheckout(t *testing.T) {
	t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "runner-checkout-token")
	root := t.TempDir()
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(filepath.Join(state, "8"), 0755); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(root, "core-key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://core.invalid/api")
	c := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		if filepath.Base(req.URL.Path) != "analysis_checkout_key" || args["session_id"] != float64(8) {
			t.Fatal(req.URL, args)
		}
		return response(200, "local-fixture-private-key"), nil
	})}}
	dir := filepath.Join(state, "8")
	j := jobFiles{id: 8, volume: "logos_agent_ws_fixture", stateDir: dir, stateBind: "/daemon/8", artBind: "/daemon/artifacts/8"}
	sha := strings.Repeat("a", 40)
	phases := []string{}
	failed := false
	e := &engine{owner: "owner", http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
		switch {
		case path == "containers/create":
			var body struct {
				Labels     map[string]string
				Env        []string
				HostConfig struct{ Binds []string }
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			phase := body.Labels["logos.agent.helper"]
			phases = append(phases, phase)
			if !slices.Contains(body.HostConfig.Binds, "/daemon/8/deploy_key:/logos/deploy_key:ro") || !slices.Contains(body.Env, "LOGOS_SESSION_ANALYSIS_TARGET_SHA="+sha) || !slices.Contains(body.Env, "LOGOS_REPO_URL=ssh://git@github.com/example/project.git") || slices.ContainsFunc(body.Env, func(v string) bool {
				return strings.HasPrefix(v, "GITHUB_TOKEN=") || strings.Contains(v, "local-fixture-private-key")
			}) {
				t.Fatal(body)
			}
			f, err := os.Stat(filepath.Join(dir, "deploy_key"))
			if err != nil || f.Mode().Perm() != 0600 {
				t.Fatal(err)
			}
			return response(201, record{"Id": phase}), nil
		case strings.HasSuffix(path, "/json"):
			out := 0
			if failed {
				out = 1
			}
			return response(200, record{"State": record{"Status": "exited", "ExitCode": out}}), nil
		case strings.HasSuffix(path, "/start") || req.Method == http.MethodDelete:
			return response(204, nil), nil
		}
		return nil, errors.New("unexpected Docker route")
	})}}
	s := newSessionManager(&worker{cfg: config{state: state, egressNet: "helper", workspace: "fixture:local"}, core: c, engine: e})
	row := record{"id": 8, "no_push": true, "trigger_kind": "analysis", "team_repository_id": 4, "repo_slug": "example/project", "repo_url": "https://github.com/example/project.git", "workflow_analysis_target": map[string]any{"sha": sha}}
	for _, fail := range []bool{false, true} {
		failed = fail
		phases = nil
		vars := map[string]string{"LOGOS_SESSION_PHASE": "prepare", "LOGOS_REPO_URL": checkoutURL(row)}
		err := s.analysisCheckout(t.Context(), j, row, vars)
		if (err != nil) != fail {
			t.Fatal(fail, err)
		}
		want := []string{"ssh-trust", "prepare"}
		if fail {
			want = want[:1]
		}
		if !slices.Equal(phases, want) {
			t.Fatal(phases)
		}
		if _, err := os.Lstat(filepath.Join(dir, "deploy_key")); !os.IsNotExist(err) {
			t.Fatal("retained checkout credential", err)
		}
	}
	row["repo_url"] = "https://github.com/unrelated/project"
	if err := s.analysisCheckout(t.Context(), j, row, map[string]string{}); err == nil {
		t.Fatal("unbound repository accepted key")
	}
}
func TestAnalysisIngestUsesRunnerOwnedCommitProof(t *testing.T) {
	f := followupFixture(t, record{"id": 42, "trigger_kind": "analysis"})
	dir := filepath.Join(f.s.w.cfg.artifacts, "42")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("d", 40)
	f.file(t, true, "checkout_baseline.json", fmt.Sprintf(`{"checkout_sha":"%s"}`, sha))
	f.file(t, false, "analysis.json", `{"tracked":true,"trusted_sha":"forged"}`)
	f.row["workflow_analysis_target"] = map[string]any{"sha": sha}
	var calls []string
	f.s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		op := filepath.Base(req.URL.Path)
		calls = append(calls, op)
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		if op == "submit_analysis" && args["trusted_sha"] != sha {
			t.Fatal(args)
		}
		if op == "mark_analysis_failed" && stringAt(args, "error") == "" {
			t.Fatal(args)
		}
		return response(200, nil), nil
	})
	if err := f.s.ingestAnalysis(t.Context(), f.row); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "analysis.json")); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ingestAnalysis(t.Context(), f.row); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"submit_analysis", "mark_analysis_failed"}) {
		t.Fatal(calls)
	}
}

func TestFleetConfigurationStopsOnRevokedReadOnlyKey(t *testing.T) {
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "runner-checkout-token")
	row := record{"id": 8, "trigger_kind": "security-fleet", "trigger_ref": "inventory:configuration", "repo_slug": "example/project"}
	fixture := followupFixture(t, row)
	row["no_push"] = true
	calls := 0
	fixture.s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		if filepath.Base(req.URL.Path) != "fleet_configuration_key" || args["session_id"] != float64(8) {
			t.Fatalf("unexpected key request %s %v", req.URL, args)
		}
		calls++
		return response(200, nil), nil
	})
	dir := t.TempDir()
	key := filepath.Join(dir, "deploy_key")
	if err := os.WriteFile(key, []byte("expired fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"LOGOS_REPO_URL": checkoutURL(row)}
	err := fixture.s.prepareRepository(t.Context(), jobFiles{id: 8, stateDir: dir}, row, "", nil, vars)
	if err == nil || calls != 1 || vars["GITHUB_TOKEN"] != "" {
		t.Fatal(err, calls)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatal("expired file retained", err)
	}
}
