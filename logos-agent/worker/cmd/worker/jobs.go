package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

var branchSafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
var commitHash = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

func branchName(id int64, workspace string) string {
	safe := branchSafe.ReplaceAllString(workspace, "-")
	safe = strings.Trim(safe[:min(len(safe), 40)], "-")
	if safe == "" {
		safe = "workspace"
	}
	return fmt.Sprintf("%s%s/session-%d", env("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/"), safe, id)
}
func validBranch(v string) bool {
	if v == "" || strings.HasPrefix(v, "-") {
		return false
	}
	for _, name := range strings.Split(env("LOGOS_AGENT_PROTECTED_BRANCHES", "main,develop"), ",") {
		if n := strings.TrimSpace(name); v == n || filepath.Base(v) == n {
			return false
		}
	}
	return true
}
func safeMount(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && !strings.ContainsAny(path, ":\n\r")
}
func readDoc(dir, name string, limit int64) (record, error) {
	b, err := artifact(dir, name, limit)
	if err != nil {
		return nil, err
	}
	var r record
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err = dec.Decode(&r); err != nil || r == nil {
		return nil, errors.New("invalid session document")
	}
	return r, nil
}

type jobFiles struct {
	id                                                          int64
	branch, cache, volume, artDir, stateDir, artBind, stateBind string
	mb                                                          int
	workspace                                                   record
	verification                                                *helperReport
}

// The workspace runs under a different UID and reads named files on a
// read-only mount. A restrictive worker umask must not prevent traversal.
func allowStateTraversal(path string) error {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Chmod(0711)
}

func (s *sessionManager) files(ctx context.Context, row record) (jobFiles, error) {
	j := jobFiles{id: idAt(row, "id"), mb: int(idAt(row, "memory_mb"))}
	if j.mb <= 0 {
		j.mb = s.w.cfg.defaultMB
	}
	if err := s.w.core.store(ctx, "get_workspace", record{"workspace_id": idAt(row, "workspace_id")}, false, &j.workspace); err != nil || j.workspace == nil {
		return j, errors.New("workspace missing")
	}
	j.branch = stringAt(row, "branch_name")
	if j.branch == "" {
		j.branch = branchName(j.id, stringAt(j.workspace, "name"))
	}
	if !validBranch(j.branch) {
		return j, errors.New("refusing protected session branch")
	}
	j.volume = stringAt(j.workspace, "volume_name")
	if !strings.HasPrefix(j.volume, "logos_agent_ws_") || strings.ContainsAny(j.volume, "/:\\") {
		return j, errors.New("invalid workspace volume")
	}
	if _, err := s.w.engine.volume(ctx, j.volume, map[string]string{"logos.agent.workspace": stringAt(j.workspace, "name")}); err != nil {
		return j, err
	}
	if usesRepositorySandbox(row) {
		if err := ensureCache(ctx, s.w.engine, &j); err != nil {
			return j, err
		}
	}
	art, err := s.w.engine.volume(ctx, s.w.cfg.artVolume, map[string]string{"logos.agent": "artifacts"})
	if err != nil {
		return j, err
	}
	state, err := s.w.engine.volume(ctx, s.w.cfg.stateVolume, map[string]string{"logos.agent.state": "session-state"})
	if err != nil {
		return j, err
	}
	if !safeMount(art.Mountpoint) || !safeMount(state.Mountpoint) {
		return j, errors.New("invalid Docker volume mountpoint")
	}
	sid := fmt.Sprint(j.id)
	j.artDir, j.stateDir = filepath.Join(s.w.cfg.artifacts, sid), filepath.Join(s.w.cfg.state, sid)
	j.artBind, j.stateBind = filepath.Join(art.Mountpoint, sid), filepath.Join(state.Mountpoint, sid)
	for _, path := range []string{j.artDir, j.stateDir} {
		if err = os.MkdirAll(path, 0755); err != nil {
			return j, err
		}
		fi, err := os.Lstat(path)
		if err != nil || !fi.IsDir() {
			return j, errors.New("session directory is not a real directory")
		}
	}
	if err = allowStateTraversal(j.stateDir); err != nil {
		return j, err
	}
	if err = os.Chown(j.artDir, envInt("LOGOS_AGENT_SESSION_UID", 10001), envInt("LOGOS_AGENT_SESSION_UID", 10001)); err != nil {
		return j, err
	}
	return j, nil
}
func (s *sessionManager) container(ctx context.Context, j jobFiles, phase, network string, environment map[string]string, scratch *scratchSpace) (string, error) {
	cfg := s.w.cfg
	id := fmt.Sprint(j.id)
	labels := map[string]string{"logos.agent.session": id, "logos.agent.managed": "true", ownerLabel: s.w.core.identity.Installation}
	name := "logos-agent-session-" + id
	mem := int64(j.mb) << 20
	host := record{
		"NetworkMode": network, "ReadonlyRootfs": true, "CapDrop": []string{"ALL"},
		"SecurityOpt": []string{"no-new-privileges:true"}, "Memory": mem, "MemorySwap": mem,
		"NanoCpus": int64(envFloat("LOGOS_AGENT_SESSION_CPUS", 2) * 1e9), "PidsLimit": envInt("LOGOS_AGENT_SESSION_PIDS_LIMIT", 512),
		"AutoRemove": false, "RestartPolicy": record{"Name": "no"},
	}
	binds := []string{j.volume + ":/workspace", j.artBind + ":/artifacts"}
	payload := record{"Image": cfg.workspace, "Labels": labels, "WorkingDir": "/workspace", "User": "agent", "Tty": false, "OpenStdin": false, "HostConfig": host}
	if phase == "agent" {
		binds = append(binds, j.stateBind+":/logos/state:ro")
		if j.cache != "" {
			binds = append(binds, j.cache+":/cache")
		}
		if network != cfg.localNet && network != cfg.cloudNet {
			return "", errors.New("untrusted session needs an internal network")
		}
		if err := s.w.engine.network(ctx, network, true); err != nil {
			return "", err
		}
	} else {
		labels["logos.agent.helper"] = phase
		random, err := uuid()
		if err != nil {
			return "", err
		}
		name = "logos-agent-" + phase + "-" + id + "-" + random[:8]
		switch phase {
		case "screenshot":
			if network != cfg.egressNet || scratch != nil {
				return "", errors.New("invalid screenshot network")
			}
			delete(labels, "logos.agent.helper")
			labels["logos.agent.screenshot"] = "true"
			payload["WorkingDir"] = "/tmp"
			payload["Entrypoint"] = []string{"node", "/usr/local/lib/screenshot.js"}
			payload["Cmd"] = []string{environment["page"], environment["output"]}
			environment = map[string]string{"HOME": "/tmp", "PLAYWRIGHT_BROWSERS_PATH": "/opt/playwright"}
			binds = []string{j.artBind + ":/artifacts"}
		case "ssh-trust", "prepare", "snapshot", "finalize":
			emptyCheckout := phase == "prepare" && environment["LOGOS_SESSION_NO_CHECKOUT"] == "1"
			if emptyCheckout {
				if network != "none" || environment["GITHUB_TOKEN"] != "" || environment["GIT_SSH_COMMAND"] != "" || environment["LOGOS_REPO_URL"] != "" || environment["LOGOS_REPO_SLUG"] != "" {
					return "", errors.New("evidence-only checkout requires an isolated empty repository")
				}
			} else if network != cfg.egressNet {
				return "", errors.New("incorrect helper network")
			}
			if environment["GIT_SSH_COMMAND"] != "" {
				withKey := environment["LOGOS_SSH_DEPLOY_KEY"] == "1"
				expected := sshCommand
				if withKey {
					if phase != "ssh-trust" && phase != "prepare" {
						return "", errors.New("deploy key is restricted to checkout")
					}
					expected += " -i /logos/deploy_key"
				}
				if environment["GIT_SSH_COMMAND"] != expected {
					return "", errors.New("invalid trusted SSH command")
				}
				mode := "ro"
				if phase == "ssh-trust" {
					mode = "rw"
					binds = nil
					payload["WorkingDir"] = "/tmp"
				}
				binds = append(binds, filepath.Join(filepath.Dir(j.stateBind), "ssh_known_hosts")+":/logos/ssh_known_hosts:"+mode)
				if withKey {
					binds = append(binds, filepath.Join(j.stateBind, "deploy_key")+":/logos/deploy_key:ro")
				}
			} else if phase == "ssh-trust" {
				return "", errors.New("SSH trust requires a known_hosts mount")
			}
		case "verify":
			if network != "none" || scratch == nil || !slotName.MatchString(scratch.slot) || !volumeName.MatchString(scratch.volume) {
				return "", errors.New("verification requires an isolated, reserved scratch slot")
			}
			for k := range environment {
				switch k {
				case "LOGOS_SESSION_PHASE", "LOGOS_VERIFICATION_PATHS", "LOGOS_VERIFICATION_TREE", "LOGOS_VERIFICATION_MODE", "LOGOS_VERIFICATION_COMMAND":
				default:
					return "", fmt.Errorf("unexpected environment variable for verification: %s", k)
				}
			}
			binds = []string{j.volume + ":/workspace:ro", j.artBind + ":/artifacts:ro"}
			if j.cache != "" {
				binds = append(binds, j.cache+":/cache:ro")
			}
			labels[scratchLabel] = "true"
			payload["Entrypoint"] = []string{"python3", "/usr/local/lib/verify_checkout.py"}
			host["LogConfig"] = record{"Type": "local", "Config": record{"max-size": "10m", "max-file": "2"}}
			host["Ulimits"] = []record{{"Name": "fsize", "Soft": 8 * gib, "Hard": 8 * gib}}
			host["Mounts"] = []record{{"Type": "volume", "Source": scratch.volume, "Target": "/logos-verifier-scratch", "ReadOnly": false, "VolumeOptions": record{"Subpath": scratch.slot, "NoCopy": true}}}
			environment = maps.Clone(environment)
			environment["LOGOS_VERIFICATION_SCRATCH_MARKER"] = scratch.marker
			environment["TMPDIR"] = "/logos-verifier-scratch"
		default:
			return "", fmt.Errorf("unsupported helper phase %q", phase)
		}
	}
	host["Binds"] = binds
	if phase != "verify" {
		if scratch != nil {
			return "", errors.New("verification scratch is restricted to the verifier")
		}
		host["Tmpfs"] = record{"/tmp": "rw,exec,nosuid,size=2g", "/home/agent/.cache": "rw,nosuid,size=2g"}
		if phase == "screenshot" {
			host["Tmpfs"] = record{"/tmp": "rw,nosuid,size=2g"}
		}
	}
	keys := slices.Sorted(maps.Keys(environment))
	vars := make([]string, 0, len(keys))
	for _, k := range keys {
		vars = append(vars, k+"="+environment[k])
	}
	payload["Env"] = vars
	var result struct{ ID string }
	if err := s.w.engine.request(ctx, "POST", "/containers/create?"+url.Values{"name": {name}}.Encode(), payload, &result); err != nil {
		return "", err
	}
	if result.ID == "" {
		return "", errors.New("Docker did not return a container ID")
	}
	return result.ID, nil
}
func (s *sessionManager) helper(ctx context.Context, j jobFiles, environment map[string]string) error {
	timeout := time.Duration(envInt("LOGOS_AGENT_HELPER_TIMEOUT_S", 600)) * time.Second
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	phase := environment["LOGOS_SESSION_PHASE"]
	if phase == "verify" {
		return s.w.engine.withScratch(ctx, func(ctx context.Context, scratch *scratchSpace) error {
			return s.runHelper(ctx, j, environment, "none", scratch)
		})
	}
	if phase == "prepare" && environment["LOGOS_SESSION_NO_CHECKOUT"] == "1" {
		return s.runHelper(ctx, j, environment, "none", nil)
	}
	if sshURL(environment["LOGOS_REPO_URL"]) {
		trust := filepath.Join(s.w.cfg.state, "ssh_known_hosts")
		f, err := os.OpenFile(trust, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return err
		}
		if err = f.Chmod(0600); err == nil {
			err = f.Chown(envInt("LOGOS_AGENT_SESSION_UID", 10001), -1)
		}
		_ = f.Close()
		if err != nil {
			return err
		}
		environment = maps.Clone(environment)
		environment["GIT_SSH_COMMAND"] = sshCommand
		if environment["LOGOS_SSH_DEPLOY_KEY"] == "1" {
			environment["GIT_SSH_COMMAND"] += " -i /logos/deploy_key"
		}
		trusted := maps.Clone(environment)
		trusted["LOGOS_SESSION_PHASE"] = "ssh-trust"
		trusted["LOGOS_ARTIFACT_DIR"] = "/tmp"
		if err = s.runHelper(ctx, j, trusted, s.w.cfg.egressNet, nil); err != nil {
			return err
		}
	}
	return s.runHelper(ctx, j, environment, s.w.cfg.egressNet, nil)
}

const sshCommand = "ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o UpdateHostKeys=no -o UserKnownHostsFile=/logos/ssh_known_hosts -o GlobalKnownHostsFile=/dev/null"

func sshURL(value string) bool {
	for _, prefix := range []string{"ssh://", "git+ssh://", "ssh+git://"} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	host, path, ok := strings.Cut(value, ":")
	return ok && host != "" && path != "" && !strings.Contains(value, "://") && !strings.Contains(host, "/")
}

func (s *sessionManager) runHelper(ctx context.Context, j jobFiles, environment map[string]string, network string, scratch *scratchSpace) error {
	phase := environment["LOGOS_SESSION_PHASE"]
	cid, err := s.container(ctx, j, phase, network, environment, scratch)
	if err != nil {
		return err
	}
	defer func() {
		clean, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		if err := s.w.engine.request(clean, "DELETE", "/containers/"+url.PathEscape(cid)+"?force=true", nil, nil); err != nil && !statusIs(err, 404) {
			s.releaseWhenStopped(cid, s.holdMemory(j.mb))
			log.Printf("could not remove session helper %s", cid)
		}
	}()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(cid)+"/start", nil, nil); err != nil {
		return err
	}
	for ctx.Err() == nil {
		var status containerInspection
		if err = s.w.engine.request(ctx, "GET", "/containers/"+url.PathEscape(cid)+"/json", nil, &status); err != nil {
			return err
		}
		if status.finished() {
			if status.State.ExitCode == nil {
				return fmt.Errorf("Docker did not report the %s helper exit code", phase)
			}
			code := *status.State.ExitCode
			var output string
			if code != 0 || phase == "verify" {
				lines := 12
				if phase == "verify" {
					lines = 40
				}
				output = s.w.engine.helperOutput(ctx, cid, lines, environment)
				if phase == "verify" && j.verification != nil {
					*j.verification = helperReport{code: code, output: output}
				}
			}
			if code != 0 {
				if output != "" {
					return fmt.Errorf("%s helper exited with status %d: %s", phase, code, output)
				}
				return fmt.Errorf("%s helper exited with status %d", phase, code)
			}
			return nil
		}
		if err = wait(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	return ctx.Err()
}
func (s *sessionManager) prepare(ctx context.Context, j jobFiles, row record, continuing bool) error {
	base := stringAt(j.workspace, "base_branch")
	repo := checkoutURL(row)
	proofDir := filepath.Join(s.w.cfg.state, "workspaces", fmt.Sprint(idAt(row, "workspace_id")))
	publication, proofErr := readDoc(proofDir, "publication.json", 64<<10)
	if proofErr != nil && !errors.Is(proofErr, os.ErrNotExist) {
		return proofErr
	}
	prbase := ""
	if stringAt(publication, "branch") == j.branch {
		prbase = stringAt(publication, "pr_base_branch")
		if prbase == "" || !commitHash.MatchString(stringAt(publication, "pushed_sha")) {
			return errors.New("invalid previous publication receipt")
		}
		base = j.branch
		if err := s.w.core.store(ctx, "set_workspace_base_branch", record{"workspace_id": idAt(row, "workspace_id"), "base_branch": base}, true, nil); err != nil {
			return err
		}
	}
	vars := map[string]string{"LOGOS_SESSION_PHASE": "prepare", "LOGOS_SESSION_BRANCH": j.branch, "LOGOS_SESSION_BASE_BRANCH": base, "LOGOS_SESSION_PR_BASE_BRANCH": prbase, "LOGOS_SESSION_ID": fmt.Sprint(j.id), "LOGOS_REPO_URL": repo, "LOGOS_ARTIFACT_DIR": "/artifacts", "LOGOS_SESSION_REPOSITORY_BRANCH": stringAt(row, "repo_base_branch")}
	if continuing {
		vars["LOGOS_SESSION_CONTINUE"] = "1"
	}
	vars["LOGOS_AGENT_GITHUB_LOGIN"] = env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")
	vars["LOGOS_REPO_SLUG"] = defaultSlug(row)
	if stringAt(row, "trigger_kind") == "analysis" {
		if err := s.analysisCheckout(ctx, j, row, vars); err != nil {
			return err
		}
	} else if err := s.prepareRepository(ctx, j, row, base, publication, vars); err != nil {
		return err
	}
	r, err := readDoc(j.artDir, "result.json", 1<<20)
	if err != nil {
		return err
	}
	sha, tip, comparison, prbase := stringAt(r, "checkout_sha"), stringAt(r, "checkout_branch_sha"), stringAt(r, "checkout_comparison_sha"), stringAt(r, "checkout_pr_base_branch")
	if !commitHash.MatchString(sha) || !commitHash.MatchString(comparison) || r["checkout_branch_sha"] == nil || (tip != "" && !commitHash.MatchString(tip)) || prbase == "" {
		return errors.New("invalid prepared checkout or branch lease")
	}
	data, err := json.Marshal(record{"checkout_sha": sha, "branch_sha": tip, "comparison_sha": comparison, "pr_base_branch": prbase})
	if err != nil {
		return err
	}
	if err = writeAtomic(filepath.Join(j.stateDir, "checkout_baseline.json"), data, 0644); err != nil {
		return err
	}
	if stringAt(row, "trigger_kind") == "review-request" {
		return writeAtomic(filepath.Join(j.stateDir, "reviewed-sha"), []byte(sha), 0644)
	}
	return nil
}
func (s *sessionManager) grant(ctx context.Context, id int64) (string, error) {
	var eligible bool
	if err := s.w.core.store(ctx, "assigned_pin_permitted", record{"session_id": id}, false, &eligible); err != nil || !eligible {
		return "", errors.New("pinned deployment no longer eligible")
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b[:])
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	var ok bool
	if err := s.w.core.store(ctx, "set_agent_inference_grant", record{"session_id": id, "digest": digest}, true, &ok); err != nil || !ok {
		return "", errors.New("could not establish session grant")
	}
	return token, nil
}

// Recovery may retry checkout only until Docker could have run the agent.
// Persist both the marker and the possibly new session directory before create.
func markAgentCreation(dir string) error {
	intent, err := os.OpenFile(filepath.Join(dir, "agent-create-intent"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = errors.Join(intent.Sync(), intent.Close()); err != nil {
		return err
	}
	for _, path := range []string{dir, filepath.Dir(dir)} {
		d, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		if err = errors.Join(d.Sync(), d.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (s *sessionManager) launch(ctx context.Context, row record) {
	if err := s.launchJob(ctx, row); err != nil && ctx.Err() == nil {
		s.settle(ctx, row, -1, err.Error())
	}
}
func (s *sessionManager) launchJob(ctx context.Context, row record) error {
	if !supportedJob(row) {
		return errors.New("unsupported session profile")
	}
	if (row["team_repository_id"] != nil || stringAt(row, "trigger_kind") == "analysis" && row["repo_slug"] != nil) && !validLinkedURL(checkoutURL(row), stringAt(row, "repo_slug")) {
		return errors.New("linked checkout URL does not match the authorized GitHub repository")
	}
	j, err := s.files(ctx, row)
	if err != nil {
		return err
	}
	var previous *string
	if err = s.w.core.store(ctx, "last_session_branch", record{"workspace_id": idAt(row, "workspace_id"), "before_session_id": j.id}, false, &previous); err != nil {
		return err
	}
	continuing := previous != nil && *previous == j.branch
	current, err := s.get(ctx, j.id)
	if err != nil || stringAt(current, "status") != "starting" || s.cancelFromJob(current) {
		return err
	}
	var images []string
	if stringAt(row, "trigger_kind") != "analysis" && !advisoryJob(row) {
		images = s.attachments(ctx, j, stringAt(row, "task"))
	}
	current, err = s.get(ctx, j.id)
	if err != nil || stringAt(current, "status") != "starting" || s.cancelFromJob(current) {
		return err
	}
	if err = s.prepare(ctx, j, row, continuing); err != nil {
		return err
	}
	model := stringAt(row, "model")
	endpoint := env("LOGOS_AGENT_SESSION_MODEL_URL", "http://logos-agent-gateway")
	token := "injected-by-logos-agent-gateway"
	network := s.w.cfg.localNet
	if remote(row) {
		token, err = s.grant(ctx, j.id)
		if err != nil {
			return err
		}
		network = s.w.cfg.cloudNet
		endpoint = "http://logos-agent-remote-gateway"
	} else {
		p, err := s.policy(ctx)
		if err != nil {
			return err
		}
		model = p.resolve(row)
		if !p.allowed || model == "" || p.names[strings.ToLower(model)] == nil {
			return errors.New("local model permission was withdrawn")
		}
		// Keep the session on the model it actually started with if the
		// default later changes during a pause or before a retry.
		if model != stringAt(row, "model") {
			row["model"] = model
			if err := s.w.core.store(ctx, "update_session", record{"session_id": j.id, "model": model}, true, nil); err != nil {
				log.Printf("could not record the model for agent session %d: %v", j.id, err)
			}
		}
	}
	vars := map[string]string{"LOGOS_SESSION_PHASE": "agent", "LOGOS_SESSION_ID": fmt.Sprint(j.id), "LOGOS_SESSION_TASK": stringAt(row, "task"), "LOGOS_SESSION_BRANCH": j.branch, "LOGOS_ARTIFACT_DIR": "/artifacts", "LOGOS_STATE_DIR": "/logos/state", "LOGOS_SESSION_REPLY_FILE": "/artifacts/reply.md", "ANTHROPIC_AUTH_TOKEN": token, "ANTHROPIC_API_KEY": "", "ANTHROPIC_BASE_URL": endpoint, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"}
	if continuing {
		vars["LOGOS_SESSION_CONTINUE"] = "1"
	}
	vars["LOGOS_SESSION_IMAGES"] = strings.Join(images, ",")
	for _, k := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL"} {
		vars[k] = model
	}
	if err = s.sessionNotes(ctx, row, vars); err != nil {
		return err
	}
	if err = markAgentCreation(j.stateDir); err != nil {
		return err
	}
	current, err = s.get(ctx, j.id)
	if err != nil || stringAt(current, "status") != "starting" || s.cancelFromJob(current) {
		return err
	}
	cid, err := s.container(ctx, j, "agent", network, vars, nil)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(cid)+"/start", nil, nil); err != nil {
		return err
	}
	ok, err := s.transition(ctx, j.id, "running", record{"container_id": cid, "branch_name": j.branch, "started_at": clockString()})
	if err != nil || !ok {
		if cleanupErr := s.cleanupID(ctx, j.id); cleanupErr != nil {
			s.releaseWhenStopped(cid, s.holdMemory(j.mb))
		}
		return err
	}
	if err = s.event(ctx, j.id, "status", record{"status": "running", "branch": j.branch}); err != nil {
		return err
	}
	s.react(ctx, row, "rocket")
	s.supervise(ctx, j.id, cid)
	return nil
}
