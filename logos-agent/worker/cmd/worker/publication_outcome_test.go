package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestPublicationSettlement(t *testing.T) {
	for _, scenario := range []string{"closed", "closed after push", "missing branch", "agent failed", "publisher failed", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			s.w.cfg.artVolume, s.w.cfg.stateVolume, s.w.cfg.egressNet = "art", "state", "helper"
			t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
			t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "fixture")
			t.Setenv("LOGOS_AGENT_VERIFICATION_SCRATCH_VOLUME", "")
			t.Setenv("LOGOS_AGENT_REPO_SLUG", "example/project")
			t.Setenv("LOGOS_AGENT_REPO_URL", "https://github.com/example/project.git")
			row := record{"id": 42, "workspace_id": 3, "container_id": "box", "branch_name": "agent/7", "task": "Issue #8, related to #9", "status": "running", "no_push": false, "open_pull_request": true, "trigger_ref": "issue-8", "trigger_kind": "issue"}
			if scenario == "missing branch" {
				delete(row, "branch_name")
			}
			if scenario == "interrupted" {
				row["status"] = "finalizing"
			}
			a.sessions = []record{row}
			a.containerState = "exited"
			state := filepath.Join(s.w.cfg.state, "42")
			if err := os.MkdirAll(state, 0755); err != nil {
				t.Fatal(err)
			}
			baseline := fmt.Sprintf(`{"checkout_sha":"%[1]s","branch_sha":"","comparison_sha":"%[1]s","pr_base_branch":"main"}`, strings.Repeat("a", 40))
			if err := os.WriteFile(filepath.Join(state, "checkout_baseline.json"), []byte(baseline), 0644); err != nil {
				t.Fatal(err)
			}
			var calls []string
			var terminal, event record
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch op := filepath.Base(req.URL.Path); op {
				case "get_workspace":
					return response(200, record{"id": 3, "name": "fixture", "base_branch": "main", "volume_name": "logos_agent_ws_test"}), nil
				case "transition_session", "add_event":
					var args record
					if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
						return nil, err
					}
					if op == "add_event" {
						if args["kind"] == "status" {
							event = args["payload"].(map[string]any)
						}
						return response(200, nil), nil
					}
					if args["expected_status"] != row["status"] {
						t.Error("wrong transition", args)
					}
					terminal = args
					row["status"] = args["target"]
					calls = append(calls, stringAt(args, "target"))
					return response(200, true), nil
				case "set_workspace_base_branch", "retry_session", "update_session":
					calls = append(calls, op)
					return response(200, nil), nil
				}
				return a.store(req)
			})
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
				if strings.HasPrefix(path, "volumes/") {
					return response(200, record{"Name": filepath.Base(path), "Mountpoint": filepath.Join(s.w.cfg.state, path)}), nil
				}
				switch path {
				case "containers/create":
					var payload struct {
						Env        []string
						Labels     map[string]string
						HostConfig struct{ NetworkMode string }
					}
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
						return nil, err
					}
					phase := payload.Labels["logos.agent.helper"]
					calls = append(calls, phase)
					if row["status"] != "finalizing" || payload.HostConfig.NetworkMode != "helper" {
						t.Error("premature helper", phase)
					}
					for _, v := range []string{"GH_TOKEN=fixture", "GITHUB_TOKEN=fixture", "LOGOS_SESSION_PHASE=" + phase, "LOGOS_SESSION_CLOSES=8", "LOGOS_SESSION_OPEN_PR=1", "LOGOS_SESSION_BRANCH=agent/7"} {
						if !slices.Contains(payload.Env, v) {
							t.Error("missing", v)
						}
					}
					return response(201, record{"Id": phase}), nil
				case "containers/snapshot/start", "containers/finalize/start":
					result := record{"candidate_paths": []string{"file"}, "candidate_tree": strings.Repeat("b", 40)}
					if path == "containers/finalize/start" {
						result = record{"closed_pr_number": 41}
						if scenario == "closed after push" {
							result["pushed_sha"], result["published_tree"], result["pr_base_branch"] = strings.Repeat("c", 40), strings.Repeat("b", 40), "main"
						}
					}
					data, err := json.Marshal(result)
					if err != nil {
						return nil, err
					}
					return response(204, nil), os.WriteFile(filepath.Join(s.w.cfg.artifacts, "42", "result.json"), data, 0644)
				case "containers/snapshot/json", "containers/finalize/json":
					code := 0
					if scenario == "publisher failed" && path == "containers/finalize/json" {
						code = 1
					}
					return response(200, record{"State": record{"Status": "exited", "ExitCode": code}}), nil
				case "containers/finalize/logs", "containers/finalize", "containers/snapshot":
					return response(204, nil), nil
				}
				return a.docker(req)
			})
			code := 0
			want := []string{"finalizing", "snapshot", "finalize", "cancelled"}
			switch scenario {
			case "agent failed":
				code = 1
				want = []string{"failed", "retry_session"}
			case "missing branch":
				want = []string{"finalizing", "failed", "retry_session"}
			case "publisher failed":
				want = []string{"finalizing", "snapshot", "finalize", "failed", "retry_session"}
			case "interrupted":
				want = want[1:]
			}
			if err := s.recordOutcome(t.Context(), 42, code, ""); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, want) || terminal["target"] != event["status"] || !slices.Equal(a.actions, []string{"containers/box"}) || s.held() != 0 {
				t.Fatal(calls, terminal, event, a.actions)
			}
			if _, err := os.Stat(filepath.Join(s.w.cfg.state, "workspaces", "3", "publication.json")); !os.IsNotExist(err) {
				t.Fatal("unexpected publication receipt", err)
			}
			if row["status"] == "cancelled" && (!strings.Contains(stringAt(terminal, "error"), "#41") || event["reason"] != terminal["error"]) {
				t.Fatal(terminal, event)
			}
			if scenario == "publisher failed" && !strings.Contains(stringAt(terminal, "error"), "finalize helper exited") {
				t.Fatal(terminal)
			}
		})
	}
}
