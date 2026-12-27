package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

const publishedURL = "https://github.com/example/project/pull/42"

type publicationFixture struct {
	*admissionFixture
	t                          *testing.T
	row                        record
	tree, sha                  string
	order                      []string
	resume                     bool
	pauseStarted, releasePause chan struct{}
	pauseDone                  chan error
}

func newPublication(t *testing.T, resume bool) *publicationFixture {
	t.Helper()
	f := &publicationFixture{admissionFixture: newAdmission(t), t: t, resume: resume, tree: strings.Repeat("b", 40), sha: strings.Repeat("c", 40)}
	s := f.manager
	s.ctx = t.Context()
	s.w.cfg.artVolume, s.w.cfg.stateVolume, s.w.cfg.egressNet = "art", "state", "helper"
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "fixture")
	t.Setenv("LOGOS_AGENT_REPO_SLUG", "example/project")
	t.Setenv("LOGOS_AGENT_REPO_URL", "https://github.com/example/project.git")
	t.Setenv("LOGOS_AGENT_PR_REVIEWERS", "reviewer")
	f.row = record{"id": 42, "workspace_id": 3, "container_id": "box", "branch_name": "agent/7", "task": "Update the fixture", "status": "running", "no_push": false, "open_pull_request": true}
	if resume {
		f.row["status"] = "finalizing"
	}
	f.sessions = []record{f.row}
	f.containerState = "exited"
	state := filepath.Join(s.w.cfg.state, "42")
	if err := os.MkdirAll(state, 0755); err != nil {
		t.Fatal(err)
	}
	baseline := fmt.Sprintf(`{"checkout_sha":"%[1]s","branch_sha":"","comparison_sha":"%[1]s","pr_base_branch":"release"}`, strings.Repeat("a", 40))
	if err := os.WriteFile(filepath.Join(state, "checkout_baseline.json"), []byte(baseline), 0644); err != nil {
		t.Fatal(err)
	}
	s.w.core.http.Transport = roundTrip(f.core)
	s.w.engine.http.Transport = mountedVerifier(t, roundTrip(f.engine))
	return f
}

func (f *publicationFixture) core(req *http.Request) (*http.Response, error) {
	op := filepath.Base(req.URL.Path)
	switch op {
	case "get_workspace":
		return response(200, record{"id": 3, "name": "fixture", "base_branch": "release", "volume_name": "logos_agent_ws_test"}), nil
	case "transition_session", "add_event", "set_workspace_base_branch":
	default:
		return f.store(req)
	}
	var args record
	if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
		return nil, err
	}
	switch op {
	case "set_workspace_base_branch":
		if args["base_branch"] != "agent/7" || args["workspace_id"] != 3.0 {
			f.t.Error("wrong workspace", args)
		}
		f.order = append(f.order, "workspace")
	case "transition_session":
		target := stringAt(args, "target")
		if target == "paused" && args["expected_status"] == "running" && f.row["status"] == "finalizing" {
			f.order = append(f.order, "refused pause")
			return response(200, false), nil
		}
		if args["expected_status"] != f.row["status"] || target == "succeeded" && (args["pr_url"] != publishedURL || args["exit_code"] != 0.0 || args["error"] != nil) {
			f.t.Error("wrong transition", args)
		}
		f.row["status"] = target
		f.order = append(f.order, target)
		return response(200, true), nil
	case "add_event":
		payload := args["payload"].(map[string]any)
		switch args["kind"] {
		case "status":
			f.order = append(f.order, "status "+stringAt(payload, "status"))
		case "pull_request":
			f.order = append(f.order, stringAt(payload, "url"))
		}
	}
	return response(200, nil), nil
}

func (f *publicationFixture) create(req *http.Request) (*http.Response, error) {
	var payload struct {
		Env        []string
		Labels     map[string]string
		HostConfig struct{ NetworkMode string }
	}
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		return nil, err
	}
	phase := payload.Labels["logos.agent.helper"]
	f.order = append(f.order, phase)
	if f.row["status"] != "finalizing" {
		f.t.Error("created helper before claim", phase)
	}
	has := func(v string) bool { return slices.Contains(payload.Env, v) }
	if phase == "verify" {
		if payload.HostConfig.NetworkMode != "none" || !has("LOGOS_VERIFICATION_TREE="+f.tree) || has("GH_TOKEN=fixture") || has("GITHUB_TOKEN=fixture") {
			f.t.Error("invalid verification authority")
		}
	} else {
		if payload.HostConfig.NetworkMode != "helper" || !has("GH_TOKEN=fixture") || !has("GITHUB_TOKEN=fixture") {
			f.t.Error("missing publisher authority", phase)
		}
		if phase == "finalize" {
			for _, v := range []string{"LOGOS_SESSION_VERIFIED_TREE=" + f.tree, "LOGOS_SESSION_VERIFICATION=passed", "LOGOS_SESSION_PR_BASE_BRANCH=release", "LOGOS_SESSION_BRANCH=agent/7", "LOGOS_SESSION_CLOSES=", "LOGOS_SESSION_OPEN_PR=1", "LOGOS_SESSION_PR_REVIEWERS=reviewer"} {
				if !has(v) {
					f.t.Error("missing", v)
				}
			}
		}
	}
	return response(201, record{"Id": phase}), nil
}

func (f *publicationFixture) engine(req *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
	if strings.HasPrefix(path, "volumes/") {
		return response(200, record{"Name": filepath.Base(path), "Mountpoint": filepath.Join(f.manager.w.cfg.state, path)}), nil
	}
	switch path {
	case "containers/create":
		return f.create(req)
	case "containers/json":
		if f.resume {
			return response(200, []record{}), nil
		}
	case "containers/box/pause":
		close(f.pauseStarted)
		<-f.releasePause
		return response(204, nil), nil
	case "containers/snapshot/start", "containers/finalize/start":
		result := record{"candidate_paths": []string{"file"}, "candidate_tree": f.tree}
		if path == "containers/finalize/start" {
			if f.pauseStarted != nil {
				f.racePause(req.Context())
			}
			result = record{"published_tree": f.tree, "pushed_sha": f.sha, "pr_base_branch": "release", "pr_url": publishedURL}
		}
		data, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		return response(204, nil), os.WriteFile(filepath.Join(f.manager.w.cfg.artifacts, "42", "result.json"), data, 0644)
	case "containers/snapshot/json", "containers/verify/json", "containers/finalize/json":
		return response(200, record{"State": record{"Status": "exited", "ExitCode": 0}}), nil
	case "containers/verify/start", "containers/verify/logs":
		return response(204, nil), nil
	case "containers/finalize", "containers/verify", "containers/snapshot":
		if req.Method != "DELETE" {
			f.t.Error("expected helper removal", path)
		}
		f.order = append(f.order, "remove "+filepath.Base(path))
		return response(204, nil), nil
	}
	return f.docker(req)
}

func (f *publicationFixture) racePause(ctx context.Context) {
	// The scheduler sees the committed finalizing row. An older pause has
	// already reached Docker and returns while the publisher still owns it.
	if err := f.manager.schedule(ctx); err != nil {
		f.t.Error(err)
	}
	if err := f.manager.watchCapacity(ctx); err != nil {
		f.t.Error(err)
	}
	close(f.releasePause)
	if err := <-f.pauseDone; err != nil {
		f.t.Error(err)
	}
}

// Exercise settlement with a real private scratch reservation. The verifier
// and publisher HTTP endpoints stand in for the one-shot containers.
func TestVerifiedPublicationAndRecovery(t *testing.T) {
	if os.Getenv("LOGOS_TEST_MOUNTED_VERIFIER") != "1" {
		t.Skip("requires a fresh mounted Docker volume")
	}
	for _, scenario := range []string{"running", "restart", "pause"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newPublication(t, scenario == "restart")
				s := f.manager
				var want []string
				if scenario == "pause" {
					f.mode, f.containerState = "paused", "running"
					f.pauseStarted, f.releasePause, f.pauseDone = make(chan struct{}), make(chan struct{}), make(chan error, 1)
					stale := maps.Clone(f.row)
					go func() { f.pauseDone <- s.freeze(t.Context(), stale, "capacity") }()
					<-f.pauseStarted
					f.containerState = "exited"
				}
				if f.resume {
					if err := s.reconcile(t.Context()); err != nil {
						t.Fatal(err)
					}
					s.tasks.Wait()
				} else {
					if err := s.recordOutcome(t.Context(), 42, 0, ""); err != nil {
						t.Fatal(err)
					}
					want = append(want, "finalizing")
				}
				want = append(want, "snapshot", "remove snapshot", "verify", "remove verify", "finalize")
				if scenario == "pause" {
					want = append(want, "refused pause")
				}
				want = append(want, "remove finalize", "workspace", "succeeded", "status succeeded", publishedURL)
				if !slices.Equal(f.order, want) || s.held() != 0 || len(s.jobs) != 0 || (!f.resume && !slices.Contains(f.actions, "containers/box")) {
					t.Fatal(f.order, f.actions, s.held())
				}
				verdict, err := readDoc(filepath.Join(s.w.cfg.state, "42"), "verification.json", 65536)
				if err != nil || verdict["status"] != "passed" || verdict["tree"] != f.tree {
					t.Fatal(err, verdict)
				}
				receipt, err := readDoc(filepath.Join(s.w.cfg.state, "workspaces", "3"), "publication.json", 65536)
				if err != nil || receipt["branch"] != "agent/7" || receipt["pushed_sha"] != f.sha || receipt["tree"] != f.tree || receipt["pr_base_branch"] != "release" {
					t.Fatal(err, receipt)
				}
			})
		})
	}
}
