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

func TestLaunchCrossesTrustedCheckoutAndInternalAgentPhases(t *testing.T) {
	for _, profile := range []string{"platform", "default model", "default memory", "linked", "offline evidence", "registered evidence", "registered patch", "draft without verifier", "mismatched publication"} {
		t.Run(profile, func(t *testing.T) { checkLaunch(t, profile, false) })
	}
}

func TestRecoveryResumesAnInterruptedDraft(t *testing.T) {
	checkLaunch(t, "draft without verifier", true)
}

func checkLaunch(t *testing.T, profile string, recovering bool) {
	linkedRepo := profile == "linked"
	emptyRepo := profile == "offline evidence"
	changed := profile == "draft without verifier" || profile == "mismatched publication"
	patch := profile == "registered patch" || changed
	registered := profile == "registered evidence" || patch
	t.Setenv("LOGOS_AGENT_VERIFICATION_SCRATCH_VOLUME", "")
	const draftURL = "https://github.com/example/project/pull/42"
	var branchUpdated bool
	root := t.TempDir()
	t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "fixture-checkout")
	t.Setenv("LOGOS_AGENT_DEFAULT_MODEL", "test")
	t.Setenv("LOGOS_AGENT_SESSION_MODEL_URL", "http://model-gateway")
	t.Setenv("LOGOS_AGENT_REPO_URL", "https://fixture.invalid/repo")
	u, _ := url.Parse("https://core.invalid/api")
	key := filepath.Join(root, "key")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	c := &coreClient{base: u, keyFile: key, identity: identity{Installation: "owner"}, http: &http.Client{}, contact: make(chan struct{})}
	row := record{"id": 1, "workspace_id": 4, "status": "starting", "no_push": true, "memory_mb": 128, "model": "test", "task": "Describe the fixture"}
	wantMemory := int64(128 << 20)
	if profile == "default memory" {
		delete(row, "memory_mb")
		wantMemory = 256 << 20
	}
	if profile == "default model" {
		row["model"] = nil
	}
	var recordedModel string
	if linkedRepo {
		row["team_repository_id"], row["repo_slug"], row["repo_url"] = 42, "example/project", "https://github.com/example/project.git"
	}
	if emptyRepo || registered {
		row["trigger_kind"], row["trigger_ref"] = "security-fleet", "security-fleet:4:1"
		if registered {
			row["repo_slug"], row["repo_url"] = "example/project", "https://github.com/example/project.git"
		}
	}
	if patch {
		row["trigger_kind"], row["no_push"], row["open_pull_request"] = "security-fix", false, true
		row["verification_command"] = "go test ./..."
	}
	var states []string
	var grantHash string
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		switch filepath.Base(req.URL.Path) {
		case "sessions_in_status":
			if args["status"] == row["status"] {
				return response(200, []record{row}), nil
			}
			return response(200, []record{}), nil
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
			if saved, ok := args["model"].(string); ok {
				if args["session_id"] != float64(1) {
					return nil, fmt.Errorf("wrong session for model update")
				}
				recordedModel = saved
			}
			if h := stringAt(args, "egress_token_hash"); h != "" {
				grantHash = h
			}
			return response(200, nil), nil
		case "add_event":
			return response(200, nil), nil
		case "set_workspace_base_branch":
			branchUpdated = true
			return response(200, nil), nil
		case "transition_session":
			row["status"] = args["target"]
			states = append(states, stringAt(args, "target"))
			if args["container_id"] != nil {
				row["container_id"], row["branch_name"] = args["container_id"], args["branch_name"]
			}
			if profile == "draft without verifier" && args["target"] == "failed" {
				if args["pr_url"] != draftURL || !strings.Contains(stringAt(args, "error"), "verification failed") {
					return nil, fmt.Errorf("missing verified draft or failure: %v", args)
				}
			} else if args["pr_url"] != nil {
				return nil, fmt.Errorf("unconfirmed PR from an agent-writable artifact")
			}
			return response(200, true), nil
		default:
			return nil, fmt.Errorf("unexpected Core request %s", req.URL)
		}
	})
	e := &engine{owner: "owner", http: &http.Client{}}
	cfg := config{state: filepath.Join(root, "state"), artifacts: filepath.Join(root, "art"), workspace: "fixture:local", egressNet: "helper", localNet: "internal", artVolume: "artifacts", stateVolume: "state", defaultMB: 256}
	// The runner and the Docker daemon see the state volume under different paths.
	stateVolume := filepath.Join(root, "volumes", cfg.stateVolume)
	if err := os.MkdirAll(stateVolume, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stateVolume, cfg.state); err != nil {
		t.Fatal(err)
	}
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
					Memory, MemorySwap          int64
					NetworkMode                 string
					Binds, CapDrop, SecurityOpt []string
					ReadonlyRootfs              bool
				}
			}
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				return nil, err
			}
			if payload.HostConfig.Memory != wantMemory || payload.HostConfig.MemorySwap != wantMemory {
				return nil, fmt.Errorf("container memory %d and swap %d, want %d", payload.HostConfig.Memory, payload.HostConfig.MemorySwap, wantMemory)
			}
			phase := payload.Labels["logos.agent.helper"]
			if phase == "" {
				phase = "agent"
				for _, item := range payload.Env {
					if strings.HasPrefix(item, "GH_TOKEN=") || strings.HasPrefix(item, "GITHUB_TOKEN=") {
						return nil, fmt.Errorf("GitHub credential supplied to untrusted agent")
					}
				}
				if !slices.Contains(payload.Env, "ANTHROPIC_AUTH_TOKEN=injected-by-logos-agent-gateway") || !slices.Contains(payload.Env, "ANTHROPIC_BASE_URL=http://model-gateway") {
					return nil, fmt.Errorf("local agent bypassed its model gateway")
				}
				state := filepath.Join(stateVolume, "1")
				art := filepath.Join(root, "volumes", cfg.artVolume, "1")
				if !slices.Contains(payload.HostConfig.Binds, state+":/logos/state:ro") || !slices.Contains(payload.HostConfig.Binds, art+":/artifacts") ||
					!slices.Contains(payload.Env, "LOGOS_STATE_DIR=/logos/state") || !slices.Contains(payload.Env, "LOGOS_ARTIFACT_DIR=/artifacts") {
					return nil, fmt.Errorf("incorrect session mounts: %v", payload.HostConfig.Binds)
				}
				if _, err := os.Stat(filepath.Join(state, "agent-create-intent")); err != nil {
					return nil, fmt.Errorf("missing intent before Docker create: %w", err)
				}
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
			if phase == "finalize" {
				if !changed || !hasToken || !slices.Contains(payload.Env, "LOGOS_SESSION_VERIFIED_TREE="+strings.Repeat("b", 40)) || !slices.Contains(payload.Env, "LOGOS_SESSION_VERIFICATION=failed") {
					return nil, fmt.Errorf("finalizer did not receive the failed verification and matching tree")
				}
			}
			if phase == "snapshot" {
				if !patch || payload.HostConfig.NetworkMode != "helper" || !hasToken || !slices.Contains(payload.Env, "LOGOS_SESSION_OPEN_PR=1") || !slices.Contains(payload.Env, "LOGOS_SESSION_CHECKOUT_SHA="+strings.Repeat("a", 40)) || !slices.Contains(payload.Env, "LOGOS_SESSION_PR_REVIEWERS=") {
					return nil, fmt.Errorf("incorrect authority for registered repository patch snapshot")
				}
			}
			if phase == "prepare" && emptyRepo {
				if payload.HostConfig.NetworkMode != "none" || hasToken || !slices.Contains(payload.Env, "LOGOS_SESSION_NO_CHECKOUT=1") || !slices.Contains(payload.Env, "LOGOS_REPO_URL=") {
					return nil, fmt.Errorf("offline inventory received checkout or network")
				}
			}
			if phase == "prepare" && !emptyRepo && (payload.HostConfig.NetworkMode != "helper" || !hasToken) {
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
			if profile == "default model" && recordedModel != "test" {
				return nil, fmt.Errorf("started with a default model without recording the resolved name: %q", recordedModel)
			}
			if _, err := os.Stat(filepath.Join(cfg.state, "1", "agent-create-intent")); err != nil {
				return nil, err
			}
			markPause(filepath.Join(cfg.state, "1"))
			if b, err := os.ReadFile(filepath.Join(stateVolume, "1", "interruptions")); err != nil || string(b) != "paused\n" {
				return nil, fmt.Errorf("pause marker not visible in session mount: %q, %v", b, err)
			}
			b := []byte(`{"tokens_in":3,"tokens_out":1,"cost_usd":0.1,"candidate_tree":"untrusted","pr_url":"https://example.invalid/unconfirmed"}`)
			return response(204, nil), os.WriteFile(filepath.Join(cfg.artifacts, "1", "result.json"), b, 0644)
		case path == "containers/snapshot/start":
			paths := []string{}
			if changed {
				paths = append(paths, "README.md")
			}
			data, err := json.Marshal(record{"candidate_tree": strings.Repeat("b", 40), "candidate_paths": paths, "comparison_tree": strings.Repeat("b", 40)})
			if err == nil {
				err = os.WriteFile(filepath.Join(cfg.artifacts, "1", "result.json"), data, 0644)
			}
			return response(204, nil), err
		case path == "containers/finalize/start":
			tree := strings.Repeat("b", 40)
			if profile == "mismatched publication" {
				tree = strings.Repeat("d", 40)
			}
			data, err := json.Marshal(record{"published_tree": tree, "pushed_sha": strings.Repeat("c", 40), "pr_base_branch": "main", "pr_url": draftURL})
			if err != nil {
				return nil, err
			}
			return response(204, nil), os.WriteFile(filepath.Join(cfg.artifacts, "1", "result.json"), data, 0644)
		case path == "containers/finalize/json" || path == "containers/prepare/json" || path == "containers/agent/json" || path == "containers/snapshot/json":
			return response(200, record{"State": record{"Status": "exited", "ExitCode": 0}}), nil
		case (path == "containers/finalize" || path == "containers/snapshot" || path == "containers/prepare") && req.Method == "DELETE", path == "containers/agent/logs":
			return response(204, nil), nil
		case path == "containers/json":
			return response(200, []any{}), nil
		default:
			return nil, fmt.Errorf("unexpected Docker request %s", req.URL)
		}
	})
	s := newSessionManager(&worker{cfg: cfg, core: c, engine: e})
	if profile == "rejected start" || profile == "lost launch" || profile == "rejected start and removal" {
		checkRejectedLaunch(t, s, row, profile)
		return
	}
	wantFailure := []string{"running", "finalizing", "failed"}
	if recovering {
		recoverDraft(t, s, row)
		wantFailure = []string{"failed"}
		if phases["agent"] || phases["prepare"] || !phases["snapshot"] {
			t.Fatal("unexpected recovery phases", phases)
		}
	} else if err := s.launchJob(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if changed {
		proof, err := readDoc(filepath.Join(cfg.state, "1"), "verification.json", 65536)
		if err != nil || proof["status"] != "failed" || !phases["finalize"] || !slices.Equal(states, wantFailure) {
			t.Fatal(err, proof, phases, states)
		}
		receipt, err := readDoc(filepath.Join(cfg.state, "workspaces", "4"), "publication.json", 65536)
		if profile == "draft without verifier" {
			if err != nil || !branchUpdated || receipt["tree"] != proof["tree"] || receipt["pushed_sha"] != strings.Repeat("c", 40) {
				t.Fatal(err, receipt, branchUpdated)
			}
		} else if !os.IsNotExist(err) || branchUpdated {
			t.Fatal("unverified publication advanced the workspace", err, receipt)
		}
		return
	}
	if patch {
		proof, err := readDoc(filepath.Join(cfg.state, "1"), "verification.json", 65536)
		if err != nil || proof["status"] != "skipped" || proof["tree"] != strings.Repeat("b", 40) || !phases["snapshot"] || phases["finalize"] {
			t.Fatal("no-change patch did not use trusted snapshot", proof, err, phases)
		}
	}
	if !slices.Equal(states, []string{"running", "finalizing", "succeeded"}) || !phases["agent"] || !phases["prepare"] {
		t.Fatal(states, phases)
	}
}

func TestRecoveryCancelsARepositoryUnlinkedDuringDowntime(t *testing.T) {
	u, _ := url.Parse("https://core.invalid/api")
	key := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(key, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	row := record{"id": 7, "status": "running", "no_push": false, "repo_slug": "example/project", "repo_url": "https://github.com/example/project.git", "error": "cancel_requested: repository link removed or retargeted"}
	if supportedJob(row) {
		t.Fatal("unlinked job still has checkout authority")
	}
	c := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		switch filepath.Base(req.URL.Path) {
		case "sessions_in_status":
			if args["status"] == row["status"] {
				return response(200, []record{row}), nil
			}
			return response(200, []record{}), nil
		case "get_session":
			return response(200, row), nil
		case "transition_session":
			if args["target"] != "cancelled" || args["expected_status"] != "running" {
				return nil, fmt.Errorf("unexpected transition %v", args)
			}
			row["status"] = "cancelled"
			return response(200, true), nil
		case "add_event":
			return response(200, nil), nil
		}
		return nil, fmt.Errorf("unexpected call %s", req.URL)
	})}}
	stopped, removed := false, false
	e := &engine{owner: "owner", http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/json":
			return response(200, []record{{"Id": "former", "State": "running", "Labels": record{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "7"}}}), nil
		case "/v1.45/containers/former/stop":
			if stopped {
				return nil, fmt.Errorf("duplicate stop")
			}
			stopped = true
			return response(204, nil), nil
		case "/v1.45/containers/former":
			if !stopped || removed || req.Method != "DELETE" {
				return nil, fmt.Errorf("incorrect removal")
			}
			removed = true
			return response(204, nil), nil
		}
		return nil, fmt.Errorf("unexpected Docker request %s", req.URL)
	})}}
	s := newSessionManager(&worker{core: c, engine: e})
	if err := s.reconcile(t.Context()); err != nil || row["status"] != "cancelled" || !removed || len(s.jobs) != 0 {
		t.Fatal(row, removed, err)
	}
}

// A finalizing session has already exited cleanly. The interrupted helper
// must be gone before its replacement can use the trusted checkout baseline.
func recoverDraft(t *testing.T, s *sessionManager, row record) {
	t.Helper()
	s.ctx = t.Context()
	row["status"], row["container_id"], row["branch_name"] = "finalizing", "agent", "agent/1"
	dir := filepath.Join(s.w.cfg.state, "1")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	baseline, err := json.Marshal(record{"checkout_sha": sha, "branch_sha": "", "comparison_sha": sha, "pr_base_branch": "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "checkout_baseline.json"), baseline, 0644); err != nil {
		t.Fatal(err)
	}
	docker := s.w.engine.http.Transport
	removed := false
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/json":
			if !removed {
				labels := record{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.helper": "finalize", "logos.agent.session": "1"}
				return response(200, []record{{"Id": "interrupted", "State": "running", "Labels": labels}}), nil
			}
		case "/v1.45/containers/interrupted":
			if req.Method != "DELETE" || req.URL.Query().Get("force") != "true" || removed {
				t.Error("interrupted helper must be forcibly removed once before retry")
			}
			removed = true
			return response(204, nil), nil
		case "/v1.45/containers/create":
			if !removed {
				t.Error("restarted before old helper removal")
			}
		}
		return docker.RoundTrip(req)
	})
	if err := s.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.tasks.Wait()
	if !removed || s.held() != 0 || len(s.jobs) != 0 {
		t.Fatal(removed, s.held(), s.jobs)
	}
}
