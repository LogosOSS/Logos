package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const queryTimeout = 30 * time.Second

type engine struct {
	kind, directory, project, file, envFile, service, container string
	activeFile                                                  string
	pins                                                        map[string]string
	self                                                        bool
}

func setting(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv("NODE_MANAGER_" + key)); value != "" {
		return value
	}
	return fallback
}

func interval(key string, fallback time.Duration, allowZero bool) time.Duration {
	raw := setting(key, "")
	// ParseFloat also accepts hexadecimal literals, but these settings use decimal seconds.
	if strings.ContainsAny(raw, "xX") {
		return fallback
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(seconds) {
		return fallback
	}
	if allowZero && seconds == 0 {
		return 0
	}
	nanos := seconds * float64(time.Second)
	if nanos < 1 || nanos >= float64(math.MaxInt64) {
		return fallback
	}
	return time.Duration(nanos)
}

func pullTimeout() time.Duration {
	return interval("PULL_TIMEOUT_S", 30*time.Minute, false)
}

func flagEnabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

var invalidProjectCharacters = regexp.MustCompile(`[^a-z0-9_-]`)

func composeProjectName(directory string) string {
	// The last real component names the project, even in a path ending in "/.".
	// Do not resolve ".." through possible symbolic links.
	var base string
	for part := range strings.SplitSeq(directory, string(filepath.Separator)) {
		if part != "" && part != "." {
			base = part
		}
	}
	name := invalidProjectCharacters.ReplaceAllString(strings.ToLower(base), "")
	if name == "" {
		return "logos-workernode"
	}
	return name
}

func configuredEngine(self bool) engine {
	kind := strings.ToLower(setting("KIND", "worker"))
	dir, file, own := "/opt/logos-workernode", "docker-compose.yml", "logos-node-manager"
	switch kind {
	case "core":
		dir, file, own = "/opt/logos", "docker-compose.yaml", "logos-deployer"
	case "agent_worker":
		dir, file, own = "/opt/logos-agent-worker", "compose.worker.yaml", "logos-agent-worker-deployer"
	default:
		kind = "worker"
	}
	dir = setting("PROJECT_DIR", dir)
	project := composeProjectName(dir)
	if kind == "agent_worker" {
		project = "logos-agent-worker"
	}
	e := engine{
		kind: kind, directory: dir, project: setting("PROJECT_NAME", project),
		file: setting("COMPOSE_FILE", filepath.Join(dir, file)), envFile: setting("ENV_FILE", filepath.Join(dir, ".env")),
		service: setting("SERVICE", "logos-workernode"), container: setting("CONTAINER", "logos-workernode"), self: self,
	}
	if self {
		project = e.project
		file = e.file
		if kind != "worker" {
			project, file = own, filepath.Join(dir, "docker-compose.deployer.yml")
		}
		e.project, e.file = setting("SELF_PROJECT_NAME", project), setting("SELF_COMPOSE_FILE", file)
		e.service, e.container = setting("SELF_SERVICE", own), setting("SELF_CONTAINER", own)
	}
	return e
}

// The runtime image installs the Docker CLI at this path.
var dockerCommand = func(args ...string) *exec.Cmd {
	return exec.Command("/usr/local/bin/docker", args...)
}

// Keep the command output separate so a short status report can show the
// actual error without the progress lines or the process exit prefix.
type dockerFailure struct {
	command       string
	cause         error
	output        string
	missingObject bool
}

func (e *dockerFailure) Error() string {
	return fmt.Sprintf("docker %s: %v: %s", e.command, e.cause, e.output)
}
func (e *dockerFailure) Unwrap() error { return e.cause }

func dockerTail(err error, count int) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "the command timed out"
	}
	if failed, ok := errors.AsType[*dockerFailure](err); ok {
		lines := strings.FieldsFunc(failed.output, func(r rune) bool { return r == '\n' || r == '\r' })
		if len(lines) > 0 {
			return strings.Join(lines[max(0, len(lines)-count):], "\n")
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return fmt.Sprintf("exit code %d", exit.ExitCode())
		}
	}
	return err.Error()
}

// Docker's Compose plugin starts child processes. Cancel the group so a timed out
// command cannot outlive its caller and race its retry.
func docker(ctx context.Context, timeout time.Duration, env map[string]string, args ...string) (string, error) {
	return invokeDocker(ctx, timeout, env, args[0] == "logs", args...)
}

// Only the command determines whether stderr contains service logs. A project
// or service can itself be named "logs".
func invokeDocker(ctx context.Context, timeout time.Duration, env map[string]string, logs bool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := dockerCommand(args...)
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = os.Environ()
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	stdout, stderr, err := runDocker(ctx, cmd, 10*time.Second)
	// A logs command can return useful output even on a nonzero exit.
	if logs {
		out := strings.TrimRightFunc(stdout, unicode.IsSpace)
		warnings := strings.TrimRightFunc(stderr, unicode.IsSpace)
		if out != "" && warnings != "" {
			out += "\n"
		}
		return out + warnings, err
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("docker: command not found: %w", err)
		}
		if _, exited := errors.AsType[*exec.ExitError](err); !exited {
			return "", err
		}
		lines := strings.Split(strings.TrimSpace(stderr+"\n"+stdout), "\n")
		return "", &dockerFailure{
			command: args[0], cause: err,
			output:        strings.Join(lines[max(0, len(lines)-12):], "\n"),
			missingObject: noSuchDockerObject.MatchString(stderr),
		}
	}
	return strings.TrimSpace(stdout), nil
}

// Keep both streams separate until the caller chooses how to report a failure.
func runDocker(ctx context.Context, cmd *exec.Cmd, grace time.Duration) (string, string, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return "", "", err
	}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- cmd.Wait()
	}()
	var err error
	select {
	case err = <-done:
		// A failed CLI can exit before the deadline. WaitDelay reports
		// ErrWaitDelay for status zero and ExitError for other statuses.
		if err != nil && syscall.Kill(-cmd.Process.Pid, 0) == nil {
			stopDockerGroup(cmd.Process.Pid, done, grace)
		}
	case <-ctx.Done():
		stopDockerGroup(cmd.Process.Pid, done, grace)
		err = ctx.Err()
	}
	return stdout.String(), stderr.String(), err
}

// WaitDelay can close inherited pipes before the grace period expires. Even
// after the CLI has been reaped a Compose plugin may still hold its locks.
func stopDockerGroup(pid int, done <-chan error, grace time.Duration) {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		if syscall.Kill(-pid, 0) != nil {
			return
		}
		<-timer.C
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-done
	}
}

func (e engine) compose(ctx context.Context, timeout time.Duration, tag string, args ...string) (string, error) {
	prefix := []string{"compose", "-p", e.project}
	file := e.file
	if e.activeFile != "" {
		file = e.activeFile
		prefix = append(prefix, "--project-directory", e.directory)
	}
	env := map[string]string{}
	for k, v := range e.pins {
		env[k] = v
	}
	if tag != "" {
		env["IMAGE_TAG"] = tag
	}
	if e.self {
		env["COMPOSE_PROFILES"] = "*"
	}
	prefix = append(prefix, "-f", file, "--env-file", e.envFile)
	return invokeDocker(ctx, timeout, env, args[0] == "logs", append(prefix, args...)...)
}

type containerInfo struct {
	ID           string `json:"Id"`
	Image        string
	RestartCount int
	State        struct {
		Status              string
		Running, Restarting bool
		ExitCode            int
		Health              struct{ Status string }
	}
	Config struct {
		Image  string
		Labels map[string]string
		Env    []string
	}
	Mounts []struct {
		Source, Destination string
		RW                  bool
	}
}

func inspectContainers(ctx context.Context, ids ...string) ([]containerInfo, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	output, err := docker(ctx, queryTimeout, nil, append([]string{"inspect", "--type", "container"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var raw []*containerInfo
	if err := json.Unmarshal([]byte(output), &raw); err != nil {
		return nil, fmt.Errorf("docker inspect returned unexpected output: %w", err)
	}
	// A null response is not evidence that the project has no containers.
	if raw == nil {
		return nil, errors.New("docker inspect returned unexpected output: null")
	}
	result := make([]containerInfo, 0, len(raw))
	for _, item := range raw {
		if item == nil {
			return nil, errors.New("docker inspect returned unexpected output: null container")
		}
		result = append(result, *item)
	}
	return result, nil
}

// Inspect can fail because the CLI or its daemon socket does not exist.
// Only a missing Docker object reported on stderr means the lookup succeeded.
var noSuchDockerObject = regexp.MustCompile(`(?im)\bno such(?: (?:container|image|object)\b|\s*$)`)

func missingDockerObject(err error) bool {
	failed, ok := errors.AsType[*dockerFailure](err)
	return ok && failed.missingObject
}

func inspectOne(ctx context.Context, id string) (*containerInfo, error) {
	result, err := inspectContainers(ctx, id)
	if missingDockerObject(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(result) != 1 {
		return nil, fmt.Errorf("expected one container named %s", id)
	}
	return &result[0], nil
}

func imageID(ctx context.Context, ref string) (string, error) {
	id, err := docker(ctx, queryTimeout, nil, "image", "inspect", "--format", "{{.Id}}", ref)
	if missingDockerObject(err) {
		return "", nil
	}
	// Only an explicit missing-image response permits treating a tag as absent.
	if err == nil && (id == "" || strings.ContainsAny(id, " \t\r\n")) {
		return "", fmt.Errorf("expected one image ID for %s", ref)
	}
	return id, err
}

func (e engine) imageReference(ctx context.Context, tag string) (string, error) {
	ref, err := e.compose(ctx, time.Minute, tag, "config", "--images", e.service)
	if err == nil && len(strings.Fields(ref)) != 1 {
		err = fmt.Errorf("expected one image for service %s", e.service)
	}
	return ref, err
}

func imageParts(ref string) (string, string) {
	ref, _, _ = strings.Cut(ref, "@")
	idx := strings.LastIndexByte(ref, ':')
	if idx > strings.LastIndexByte(ref, '/') {
		return ref[:idx], ref[idx+1:]
	}
	return ref, ""
}

func envFileValue(path, key string) string {
	bytes, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	found := ""
	for _, line := range strings.Split(string(bytes), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == v[len(v)-1] && (v[0] == '\'' || v[0] == '"') {
			var decoded string
			if v[0] == '"' && json.Unmarshal([]byte(v), &decoded) == nil {
				v = decoded
			} else {
				v = v[1 : len(v)-1]
			}
		}
		found = v
	}
	return found
}

func waitContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// A failed Docker query gives no evidence that the container itself failed.
type observationError struct{ error }

func observationFailed(err error) bool {
	var transient observationError
	return errors.As(err, &transient)
}

func verifyContainer(ctx context.Context, e engine, expected string, timeout time.Duration) error {
	until := time.Now().Add(timeout)
	var since time.Time
	for {
		current, err := inspectOne(ctx, e.container)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err != nil:
			return observationError{err}
		case current == nil:
			return errors.New("the container does not exist")
		case expected != "" && current.Image != expected:
			return errors.New("the container runs an unexpected image")
		case current.State.Status == "exited" || current.State.Status == "dead":
			return fmt.Errorf("the container exited with code %d", current.State.ExitCode)
		case current.State.Restarting || current.RestartCount > 0:
			return fmt.Errorf("the container restarted %d time(s)", current.RestartCount)
		case current.State.Health.Status == "unhealthy":
			return errors.New("the health check reports the container as unhealthy")
		case current.State.Running && (current.State.Health.Status == "" || current.State.Health.Status == "healthy"):
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= interval("STABILITY_WINDOW_S", time.Minute, true) {
				return nil
			}
		default:
			since = time.Time{}
			if !time.Now().Before(until) {
				return fmt.Errorf("the container was not healthy after %g s", timeout.Seconds())
			}
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}

// The saved image and the recorded Compose file together define the previous release.
func (e engine) restore(ctx context.Context, record Record, fileKey string) error {
	image := record.stringValue("previous_image_id")
	if image == "" {
		return errors.New("there is no previous version to restore")
	}
	e.activeFile = ""
	if file := record.stringValue(fileKey); file != "" {
		if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() {
			e.activeFile = file
		}
	}
	_, tag := imageParts(record.stringValue("previous_image_ref"))
	if tag == "" {
		tag = "latest"
	}
	const attempts = 3
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := waitContext(ctx, time.Duration(attempt)*5*time.Second); err != nil {
				return err
			}
		}
		var ref string
		ref, err = e.imageReference(ctx, tag)
		if err != nil {
			continue
		}
		_, err = docker(ctx, queryTimeout, nil, "tag", image, ref)
		if err != nil {
			continue
		}
		_, err = e.compose(ctx, interval("SWAP_TIMEOUT_S", 5*time.Minute, false), tag, "up", "-d", "--no-deps", "--force-recreate", "--pull", "never", e.service)
		if err == nil {
			return verifyContainer(ctx, e, image, interval("ROLLBACK_VERIFY_TIMEOUT_S", 5*time.Minute, false))
		}
	}
	return fmt.Errorf("%w (after %d attempts)", err, attempts)
}
