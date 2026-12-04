package main

import (
	"context"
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
	var states []string
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		switch filepath.Base(req.URL.Path) {
		case "get_workspace":
			return response(200, record{"id": 4, "name": "fixture", "base_branch": "main", "volume_name": "logos_agent_ws_test"}), nil
		case "last_session_branch", "get_instructions":
			return response(200, nil), nil
		case "get_session":
			return response(200, row), nil
		case "agent_key_id":
			return response(200, 2), nil
		case "reachable_deployments":
			return response(200, []record{{"model_name": "test", "provider_type": "node", "provider_id": 1, "model_id": 4}}), nil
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
