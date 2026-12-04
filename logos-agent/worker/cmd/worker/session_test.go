package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

func TestManualLaunchCrossesTrustedCheckoutAndInternalAgentPhases(t *testing.T) {
	for _, tt := range []struct {
		name   string
		linked bool
	}{{"platform", false}, {"linked repository", true}} {
		t.Run(tt.name, func(t *testing.T) { checkManualLaunch(t, tt.linked) })
	}
}
func checkManualLaunch(t *testing.T, linkedRepo bool) {
	root := t.TempDir()
	t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "fixture-checkout")
	t.Setenv("LOGOS_AGENT_DEFAULT_MODEL", "test")
	t.Setenv("LOGOS_AGENT_REPO_URL", "https://fixture.invalid/repo")
	u, _ := url.Parse("https://core.invalid/api")
	key := filepath.Join(root, "key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	c := &coreClient{base: u, keyFile: key, identity: identity{Installation: "owner"}, http: &http.Client{}, contact: make(chan struct{})}
	row := record{"id": 1, "workspace_id": 4, "status": "starting", "no_push": true, "memory_mb": 128, "model": "test", "task": "Describe the fixture"}
	if linkedRepo {
		row["team_repository_id"], row["repo_slug"], row["repo_url"] = 42, "example/project", "https://github.com/example/project.git"
	}
	var states []string
	var grantHash string
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		switch filepath.Base(req.URL.Path) {
		case "get_workspace":
			return response(200, record{"id": 4, "name": "fixture", "base_branch": "main", "volume_name": "logos_agent_ws_test"}), nil
		case "sandbox_permissions":
			if !linkedRepo || int(args["link_id"].(float64)) != 42 || args["repo_slug"] != "example/project" {
				return nil, fmt.Errorf("wrong repository grant: %v", args)
			}
			return response(200, record{"agent_egress_hosts": []string{"packages.example.invalid"}, "agent_may_comment": false}), nil
		case "published_checkout_fork":
			if !linkedRepo || args["repo_slug"] != "example/project" || args["branch"] != "main" {
				return nil, fmt.Errorf("wrong published checkout: %v", args)
			}
			return response(200, "bot/project"), nil
		case "last_session_branch", "get_instructions":
			return response(200, nil), nil
		case "get_session":
			return response(200, row), nil
		case "agent_key_id":
			return response(200, 2), nil
		case "reachable_deployments":
			return response(200, []record{{"model_name": "test", "provider_type": "node", "provider_id": 1, "model_id": 4}}), nil
		case "update_session":
			if h := stringAt(args, "egress_token_hash"); h != "" {
				grantHash = h
			}
			return response(200, nil), nil
		case "add_event":
			return response(200, nil), nil
		case "transition_session":
			row["status"] = args["target"]
			states = append(states, stringAt(args, "target"))
			if args["container_id"] != nil {
				row["container_id"] = args["container_id"]
			}
			return response(200, true), nil
		default:
			return nil, fmt.Errorf("unexpected Core request %s", req.URL)
		}
	})
	e := &engine{owner: "owner", http: &http.Client{}}
	cfg := config{state: filepath.Join(root, "state"), artifacts: filepath.Join(root, "art"), workspace: "fixture:local", egressNet: "helper", localNet: "internal", artVolume: "artifacts", stateVolume: "state", defaultMB: 128}
	phases := map[string]bool{}
	e.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
		switch {
		case strings.HasPrefix(path, "volumes/"):
			name := strings.TrimPrefix(path, "volumes/")
			return response(200, record{"Name": name, "Mountpoint": filepath.Join(root, "volumes", name)}), nil
		case strings.HasPrefix(path, "networks/"):
			return response(200, record{"Internal": true}), nil
		case path == "containers/create":
			var payload struct {
				Env        []string
				Labels     map[string]string
				HostConfig struct {
					NetworkMode                 string
					Binds, CapDrop, SecurityOpt []string
					ReadonlyRootfs              bool
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			phase := payload.Labels["logos.agent.helper"]
			if phase == "" {
				phase = "agent"
			}
			if !payload.HostConfig.ReadonlyRootfs || !slices.Contains(payload.HostConfig.CapDrop, "ALL") || !slices.Contains(payload.HostConfig.SecurityOpt, "no-new-privileges:true") {
				return nil, fmt.Errorf("missing isolation")
			}
			for _, mount := range payload.HostConfig.Binds {
				if strings.Contains(mount, "docker.sock") {
					return nil, fmt.Errorf("unexpected daemon socket")
				}
			}
			hasToken := slices.Contains(payload.Env, "GITHUB_TOKEN=fixture-checkout")
			if phase == "prepare" && (payload.HostConfig.NetworkMode != "helper" || !hasToken) {
				return nil, fmt.Errorf("invalid checkout helper")
			}
			if phase == "agent" && (payload.HostConfig.NetworkMode != "internal" || hasToken || !slices.Contains(payload.Env, "ANTHROPIC_MODEL=test")) {
				return nil, fmt.Errorf("invalid agent")
			}
			if linkedRepo {
				switch phase {
				case "prepare":
					if !slices.Contains(payload.Env, "LOGOS_CHECKOUT_FORK_URL=https://github.com/bot/project.git") || !slices.Contains(payload.Env, "LOGOS_REPO_URL=https://github.com/example/project.git") {
						return nil, fmt.Errorf("checkout did not use linked repository and recorded fork")
					}
				case "agent":
					if !slices.Contains(payload.HostConfig.Binds, "logos_agent_cache_test:/cache") {
						return nil, fmt.Errorf("repository cache missing")
					}
					var proxy, notes string
					for _, v := range payload.Env {
						if s, ok := strings.CutPrefix(v, "HTTPS_PROXY="); ok {
							proxy = s
						}
						if s, ok := strings.CutPrefix(v, "LOGOS_SESSION_ENVIRONMENT_NOTES="); ok {
							notes = s
						}
					}
					u, err := url.Parse(proxy)
					if err != nil || u.User == nil || u.User.Username() != "session-1" || !strings.Contains(notes, "packages.example.invalid") || strings.Contains(notes, proxy) {
						return nil, fmt.Errorf("invalid session proxy or notes")
					}
					token, _ := u.User.Password()
					if len(token) < 40 || fmt.Sprintf("%x", sha256.Sum256([]byte(token))) != grantHash {
						return nil, fmt.Errorf("session proxy credential is not bound to the recorded hash")
					}
				}
			}
			phases[phase] = true
			return response(201, record{"Id": phase}), nil
		case path == "containers/prepare/start":
			b := []byte(fmt.Sprintf(`{"checkout_sha":"%[1]s","checkout_branch_sha":"","checkout_comparison_sha":"%[1]s","checkout_pr_base_branch":"main"}`, strings.Repeat("a", 40)))
			if err := os.WriteFile(filepath.Join(cfg.artifacts, "1", "result.json"), b, 0644); err != nil {
				return nil, err
			}
			return response(204, nil), nil
		case path == "containers/agent/start":
			if _, err := os.Stat(filepath.Join(cfg.state, "1", "agent-create-intent")); err != nil {
				return nil, err
			}
			b := []byte(`{"tokens_in":3,"tokens_out":1,"cost_usd":0.1}`)
			return response(204, nil), os.WriteFile(filepath.Join(cfg.artifacts, "1", "result.json"), b, 0644)
		case path == "containers/prepare/json" || path == "containers/agent/json":
			return response(200, record{"State": record{"Status": "exited", "ExitCode": 0}}), nil
		case path == "containers/prepare" && req.Method == "DELETE", path == "containers/agent/logs":
			return response(204, nil), nil
		case path == "containers/json":
			return response(200, []any{}), nil
		default:
			return nil, fmt.Errorf("unexpected Docker request %s", req.URL)
		}
	})
	s := newSessionManager(&worker{cfg: cfg, core: c, engine: e})
	if err := s.launchJob(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(states, []string{"running", "finalizing", "succeeded"}) || !phases["agent"] || !phases["prepare"] {
		t.Fatal(states, phases)
	}
}
