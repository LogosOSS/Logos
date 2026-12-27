package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDockerBinaryUsesTheInstalledImageCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if got := dockerCommand("version").Path; got != "/usr/local/bin/docker" {
		t.Fatalf("Docker resolved to %q", got)
	}
}

func fakeDocker(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	previous := dockerCommand
	dockerCommand = func(args ...string) *exec.Cmd { return exec.Command(filepath.Join(root, "docker"), args...) }
	t.Cleanup(func() { dockerCommand = previous })
	t.Setenv("NODE_MANAGER_PROJECT_DIR", root)
	t.Setenv("NODE_MANAGER_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", "0")
	t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", ".001")
	t.Setenv("NODE_MANAGER_KIND", "worker")
	t.Setenv("TRACE", filepath.Join(root, "trace"))
	if err := os.WriteFile(filepath.Join(root, "docker"), []byte("#!/bin/sh\nset -eu\nprintf '%s|%s\\n' \"$*\" \"${IMAGE_TAG:-}\" >> \"$TRACE\"\n"+body), 0755); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestGPUWorkerRollsBackRejectedImageAndRecordsItsLogs(t *testing.T) {
	root := fakeDocker(t, `
case "$1" in
    inspect)
        printf '[{"Id":"%s","Image":"%s","Config":{"Image":"repo:%s"},"State":{"Running":true,"Status":"running","Health":{"Status":"%s"}}}]' \
          "$(cat "$NODE_MANAGER_PROJECT_DIR/container")" "$(cat "$NODE_MANAGER_PROJECT_DIR/image")" \
          "$(cat "$NODE_MANAGER_PROJECT_DIR/tag")" "$(cat "$NODE_MANAGER_PROJECT_DIR/health")"
        ;;
    image)
        case "$*" in *repo:broken) echo new ;; *) echo 'No such image' >&2; exit 1 ;; esac ;;
    tag|rmi) ;;
    logs) echo 'lane startup failed' >&2 ;;
    compose)
        case "$*" in
          *'config --images'*) echo "repo:$IMAGE_TAG" ;;
          *' up '*)
            if [ "$IMAGE_TAG" = broken ]; then
              echo new > "$NODE_MANAGER_PROJECT_DIR/image"
              echo broken > "$NODE_MANAGER_PROJECT_DIR/tag"
              echo unhealthy > "$NODE_MANAGER_PROJECT_DIR/health"
            else
              echo old > "$NODE_MANAGER_PROJECT_DIR/image"
              echo running > "$NODE_MANAGER_PROJECT_DIR/tag"
              echo healthy > "$NODE_MANAGER_PROJECT_DIR/health"
            fi
            echo changed > "$NODE_MANAGER_PROJECT_DIR/container"
          ;;
          *' pull '*) ;;
          *) exit 2 ;;
        esac ;;
    *) exit 2 ;;
esac`)
	for name, value := range map[string]string{"image": "old", "container": "first", "tag": "running", "health": "healthy"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "roll", "broken", "operator")}
	e := configuredEngine(false)
	if err := e.deploy(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	saved, err := loadRecord(dir, "roll")
	if err != nil || saved["outcome"] != "rolled_back" || saved["failure"] != "verify_failed" || saved["failure_logs"] != "lane startup failed" {
		t.Fatalf("unexpected ending %v, %v", saved, err)
	}
	output, _ := os.ReadFile(filepath.Join(root, "trace"))
	for _, want := range []string{"tag old repo:previous", "up -d --no-deps --force-recreate --pull never logos-workernode|running", "rmi new"} {
		if !strings.Contains(string(output), want) {
			t.Errorf("missing %q in calls:\n%s", want, output)
		}
	}
	// The same helper resumes a manager self-update from an older persisted "verifying" record.
	t.Setenv("NODE_MANAGER_SELF_SERVICE", "logos-workernode")
	t.Setenv("NODE_MANAGER_SELF_CONTAINER", "logos-workernode")
	updir := filepath.Join(stateDirectory(), "self-update")
	r := newRecord(updir, "upgrade", "broken", "operator")
	r["phase"] = "verifying"
	r["previous_image_id"] = "old"
	r["previous_image_ref"] = "repo:running"
	r["target_image_id"] = "new"
	if err := saveRecord(updir, r); err != nil {
		t.Fatal(err)
	}
	if code := runSelfUpdate("upgrade"); code != 10 {
		t.Fatalf("expected rollback status, got %d", code)
	}
	assertRecord(t, updir, "upgrade", "rolled_back", "verify_failed")
}

func assertRecord(t *testing.T, dir, id, outcome, failure string) {
	t.Helper()
	r, err := loadRecord(dir, id)
	if err != nil || r == nil || r.stringValue("outcome") != outcome || r.stringValue("failure") != failure {
		t.Fatalf("expected %s/%s, got %v (%v)", outcome, failure, r, err)
	}
}

func TestVerificationAndImageReferenceParsing(t *testing.T) {
	ctx := context.Background()
	fakeDocker(t, "cat \"$NODE_MANAGER_PROJECT_DIR/info\"\n")
	e := configuredEngine(false)
	for _, tc := range []struct {
		id, status, health string
		restart            int
		valid              bool
	}{
		{"expected", "running", "healthy", 0, true}, {"expected", "running", "", 0, true}, {"other", "running", "healthy", 0, false},
		{"expected", "running", "unhealthy", 0, false}, {"expected", "dead", "", 0, false}, {"expected", "running", "healthy", 1, false},
	} {
		item := containerInfo{Image: tc.id, RestartCount: tc.restart}
		item.State.Status, item.State.Running, item.State.Health.Status = tc.status, true, tc.health
		out, _ := json.Marshal([]containerInfo{item})
		os.WriteFile(filepath.Join(e.directory, "info"), out, 0600)
		if (verifyContainer(ctx, e, "expected", time.Millisecond) == nil) != tc.valid {
			t.Errorf("%+v", tc)
		}
	}
	for r, want := range map[string][2]string{"registry:5555/pkg:v2": {"registry:5555/pkg", "v2"}, "repo@sha256:ABC": {"repo", ""}, "registry:5555/pkg": {"registry:5555/pkg", ""}} {
		n, tg := imageParts(r)
		if [2]string{n, tg} != want {
			t.Errorf("split %q into %s %s", r, n, tg)
		}
	}
}

func healthyAgentContainers(pins map[string]string) []containerInfo {
	var items []containerInfo
	for svc, image := range pins {
		info := containerInfo{ID: svc}
		info.Config.Labels = map[string]string{serviceLabel: svc}
		info.Config.Image = image
		info.State.Running = true
		info.State.Health.Status = "healthy"
		if svc == "workspace-image" {
			info.State.Running = false
			info.State.Status = "exited"
		}
		items = append(items, info)
	}
	return items
}

func TestProjectChecksPinnedWorkerAndWorkspace(t *testing.T) {
	root := fakeDocker(t, `
case "$1" in
  compose) printf '%s\n' agent-worker workspace-image logos-agent-gateway logos-agent-remote-gateway logos-agent-egress-proxy ;;
  ps) echo 'a b c d e' ;;
  inspect) cat "$NODE_MANAGER_PROJECT_DIR/infos" ;;
  *) exit 2 ;;
esac`)
	t.Setenv("NODE_MANAGER_KIND", "agent_worker")
	e := configuredEngine(false)
	e.pins = map[string]string{"REGISTRY": "example", "LOGOS_AGENT_IMAGE_SHA256": "one", "LOGOS_AGENT_WORKSPACE_IMAGE_SHA256": "two", "LOGOS_AGENT_MODEL_RELAY_IMAGE": "example/relay@sha256:three"}
	pins := e.expectedAgentImages()
	if pins["logos-agent-egress-proxy"] != pins["agent-worker"] || pins["logos-agent-gateway"] != e.pins["LOGOS_AGENT_MODEL_RELAY_IMAGE"] {
		t.Fatal("wrong release image for worker relays", pins)
	}
	items := healthyAgentContainers(pins)
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "build", "release", "test")}
	for _, bad := range []string{"", "logos-agent-gateway", "logos-agent-egress-proxy", "agent-worker", "workspace-image"} {
		copy := slices.Clone(items)
		for i := range copy {
			if copy[i].ID == bad {
				copy[i].Config.Image = "old"
			}
		}
		data, _ := json.Marshal(copy)
		os.WriteFile(filepath.Join(root, "infos"), data, 0600)
		ready, waiting, err := e.checkProject(context.Background(), c)
		if err != nil || ready != (bad == "") || (bad != "" && !slices.Contains(waiting.services, bad)) {
			t.Fatalf("%s, ready %v, waiting %v, error %v", bad, ready, waiting, err)
		}
	}
}

func TestSelfUpdateHelperKeepsItsIsolationAndImage(t *testing.T) {
	t.Setenv("NODE_MANAGER_DEPLOYER_KEY", "excluded")
	t.Setenv("NODE_MANAGER_ENV_FILE", "included")
	item := containerInfo{ID: "previous-container", Image: "previous-image"}
	args := helperArgs(&item, "request")
	for _, want := range []string{"--network none", "--cap-drop ALL", "--read-only", "--volumes-from previous-container", "-e NODE_MANAGER_ENV_FILE", "previous-image self-update-run request"} {
		if !strings.Contains(strings.Join(args, " "), want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, s := range args {
		if s == "NODE_MANAGER_DEPLOYER_KEY" || s == "excluded" || s == "included" {
			t.Errorf("exposed %s", s)
		}
	}
	if runSelfUpdate("..") != 2 {
		t.Error("accepted invalid request id")
	}
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	if runSelfUpdate("absent") != 3 {
		t.Error("missing update returned wrong status")
	}
}

func TestPrefetchHonorsComposeSourceChanges(t *testing.T) {
	root := fakeDocker(t, `
case "$*" in
  *'config --images'*) echo repo:release ;;
  'image inspect '*) echo current ;;
esac`)
	t.Setenv("NODE_MANAGER_ENV_FILE", filepath.Join(root, ".env"))
	e := configuredEngine(false)
	saved := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
	if err := os.MkdirAll(filepath.Dir(saved), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saved, []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ enabled, want string }{{"true", saved}, {"false", e.file}} {
		if err := os.WriteFile(e.envFile, []byte("NODE_MANAGER_COMPOSE_FROM_TAG="+tc.enabled+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := e.prefetch(t.Context(), "release"); err != nil {
			t.Fatal(err)
		}
		trace, err := os.ReadFile(filepath.Join(root, "trace"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(trace), "-f "+tc.want+" ") != 2 {
			t.Fatalf("expected image lookup and pull with %s, got %s", tc.want, trace)
		}
	}
}

func TestPrefetchRestoresMovingTag(t *testing.T) {
	root := fakeDocker(t, `
case "$1" in
  compose)
    case "$*" in
      *'config --images'*) echo repo:release ;;
      *' pull '*) echo changed > "$NODE_MANAGER_PROJECT_DIR/pulled" ;;
    esac ;;
  image)
    case "$*" in
      *repo:prefetched) echo 'No such image' >&2; exit 1 ;;
      *) if test -e "$NODE_MANAGER_PROJECT_DIR/pulled"; then echo new; else echo old; fi ;;
    esac ;;
  tag|rmi) ;;
esac`)
	if err := configuredEngine(false).prefetch(context.Background(), "release"); err != nil {
		t.Fatal(err)
	}
	trace, _ := os.ReadFile(filepath.Join(root, "trace"))
	for _, cmd := range []string{"tag new repo:prefetched", "tag old repo:release"} {
		if !strings.Contains(string(trace), cmd) {
			t.Errorf("missing %s", cmd)
		}
	}
}

func TestDockerReportsTimeoutAndCompositeExit(t *testing.T) {
	fakeDocker(t, `echo 'failure' >&2; exit 1`)
	out, err := docker(context.Background(), queryTimeout, nil, "inspect", "bad")
	if out != "" || err == nil || !strings.Contains(err.Error(), "failure") {
		t.Fatal(out, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := docker(ctx, time.Millisecond, nil, "version"); !errors.Is(err, context.Canceled) {
		t.Fatal(fmt.Sprint(err))
	}
}
