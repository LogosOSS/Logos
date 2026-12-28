package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDockerImageParts(t *testing.T) {
	for _, tc := range []struct{ ref, name, tag string }{
		{"registry.example/team/worker:latest", "registry.example/team/worker", "latest"},
		{"registry.example:5001/worker:v2", "registry.example:5001/worker", "v2"},
		{"registry.example:5001/worker", "registry.example:5001/worker", ""},
		{"worker", "worker", ""}, {"worker:pr-1", "worker", "pr-1"},
		{"registry.example/worker:v1@sha256:abc", "registry.example/worker", "v1"},
		{"registry.example/worker@sha256:abc", "registry.example/worker", ""},
	} {
		if name, tag := imageParts(tc.ref); name != tc.name || tag != tc.tag {
			t.Errorf("%s split into %q and %q", tc.ref, name, tag)
		}
	}
}

func TestDockerServiceCommands(t *testing.T) {
	for _, self := range []bool{false, true} {
		t.Run(fmt.Sprintf("self=%t", self), func(t *testing.T) {
			root := fakeDocker(t, `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$1" in
 compose)
   test "$COMPOSE_PROFILES" = "$EXPECTED_PROFILES"
   case "$*" in
    *" config --images "*) echo "repo:$IMAGE_TAG" ;;
    *" up "*) echo "$IMAGE_TAG" > running ;;
   esac ;;
 image) echo new ;;
 inspect)
   id=before
   if test -f running; then id=$(cat running); fi
   printf '[{"Id":"%s","Image":"%s","State":{"Status":"running","Running":true}}]' "$id" "$id" ;;
 tag) ;;
 *) exit 2 ;;
esac`)
			t.Setenv("COMPOSE_PROFILES", "limited")
			t.Setenv("EXPECTED_PROFILES", "limited")
			t.Setenv("IMAGE_TAG", "host")
			t.Setenv("NODE_MANAGER_PROJECT_NAME", "worker-project")
			t.Setenv("NODE_MANAGER_SERVICE", "worker")
			t.Setenv("NODE_MANAGER_CONTAINER", "worker-instance")
			t.Setenv("NODE_MANAGER_SELF_PROJECT_NAME", "own-project")
			t.Setenv("NODE_MANAGER_SELF_COMPOSE_FILE", filepath.Join(root, "own.yml"))
			t.Setenv("NODE_MANAGER_SELF_SERVICE", "manager")
			t.Setenv("NODE_MANAGER_SELF_CONTAINER", "manager-instance")
			if self {
				t.Setenv("EXPECTED_PROFILES", "*")
			}
			e := configuredEngine(self)
			c := workerOrder("order", "v2")
			c.Record["previous_container_id"] = "before"
			if err := e.pullService(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			if err := c.swapContainer(t.Context(), e); err != nil {
				t.Fatal(err)
			}
			trace := readTrace(t, root)
			service, project, file, up := "worker", "worker-project", filepath.Join(root, "docker-compose.yml"), "up -d --no-deps"
			if self {
				service, project, file, up = "manager", "own-project", filepath.Join(root, "own.yml"), "up -d --no-deps --pull never"
			}
			prefix := fmt.Sprintf("compose -p %s -f %s --env-file %s ", project, file, filepath.Join(root, ".env"))
			requireText(t, trace, prefix+"pull "+service+"|v2\n", prefix+"config --images "+service+"|v2\n", prefix+up+" "+service+"|v2\n", "inspect --type container "+service+"-instance|")
			if self {
				return
			}
			e.activeFile = filepath.Join(stateDirectory(), "compose", "order", "worker.yml")
			if err := e.pullService(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			c.Record["previous_image_id"] = "latest"
			c.Record["previous_image_ref"] = "repo:latest"
			if err := e.restore(t.Context(), c.Record, "previous_compose_file"); err != nil {
				t.Fatal(err)
			}
			trace = readTrace(t, root)
			requireText(t, trace, "compose -p worker-project --project-directory "+root+" -f "+e.activeFile+" --env-file "+e.envFile+" pull worker|v2\n", prefix+"up -d --no-deps --force-recreate --pull never worker|latest\n")
		})
	}
}

func TestDockerPullUsesConfiguredDeadline(t *testing.T) {
	fakeDocker(t, `exec sleep 30`)
	t.Setenv("NODE_MANAGER_PULL_TIMEOUT_S", "0.2")
	e := configuredEngine(false)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := e.pullService(ctx, workerOrder("order", "v2"))
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatal(err, ctx.Err())
	}
}

func TestDockerComposeImageReference(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"one", `echo repo:v2`, ""},
		{"multiple", `printf 'one:1\ntwo:2\n'`, "expected one image"},
		{"none", `exit 0`, "expected one image"},
		{"invalid", `echo 'mapping values' >&2; exit 1`, "mapping values"},
		{"logsProject", `echo repo:v2; echo warning >&2`, ""},
		{"logsService", `echo repo:v2; echo warning >&2`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fakeDocker(t, tc.reply)
			e := configuredEngine(false)
			if tc.name == "logsProject" {
				e.project = "logs"
			}
			if tc.name == "logsService" {
				e.service = "logs"
			}
			ref, err := e.imageReference(t.Context(), "v2")
			if tc.want == "" {
				if err != nil || ref != "repo:v2" {
					t.Fatal(ref, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
			trace := readTrace(t, root)
			if !strings.HasSuffix(trace, " config --images "+e.service+"|v2\n") || strings.Contains(trace, "--format") {
				t.Fatal(trace)
			}
		})
	}
}

func TestDockerConfigValidationTag(t *testing.T) {
	f := newWorkerFixture(t)
	f.bundled(t, true)
	c := workerOrder("release", "v2")
	if err := f.engine.prepare(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	requireText(t, readTrace(t, f.root), " config -q|v2\n")
}

func TestDockerConfigHash(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		cordons     int
	}{
		{"match", "echo worker abc", 0},
		{"unsupported", "echo 'unknown flag: --hash' >&2; exit 1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_SERVICE", "worker")
			calls := 0
			c := maintenanceNode(t, `
case "$1" in
 inspect) echo '[{"Image":"new","State":{"Running":true},"Config":{"Labels":{"com.docker.compose.config-hash":"abc"}}}]' ;;
 compose) `+tc.reply+` ;;
esac`, func(call string) (int, string) {
				if call != "cordon" {
					t.Fatal(call)
				}
				calls++
				return 200, `{"status":"granted","drained":true}`
			})
			c.Record["target_image_id"] = "new"
			e := configuredEngine(false)
			if err := e.drain(t.Context(), c); err != nil || calls != tc.cordons {
				t.Fatal(err, calls)
			}
			requireText(t, readTrace(t, e.directory), " config --hash worker|v2\n")
		})
	}
}

func TestDockerInspection(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"healthy", `echo '[{"Id":"instance","Image":"sha256:img","Config":{"Image":"repo:latest","Labels":{"com.docker.compose.config-hash":"hash","com.docker.compose.project":"project","com.docker.compose.service":"service","com.docker.compose.project.config_files":"/fixture/compose.yml"}},"State":{"Running":true,"Health":{"Status":"healthy"}}}]'`, ""},
		{"minimal", `echo '[{"State":{"Running":true}}]'`, ""},
		{"missing", `echo 'No such container: worker' >&2; exit 1`, ""},
		{"offline", `echo 'Cannot connect' >&2; exit 1`, "Cannot connect"},
		{"stdout", `echo 'No such container'; echo 'Cannot connect' >&2; exit 1`, "Cannot connect"},
		{"socket", `echo 'dial: no such file or directory' >&2; exit 1`, "no such file or directory"},
		{"garbage", `echo 'not json'`, "unexpected output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, tc.reply)
			c, err := inspectOne(t.Context(), "worker")
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || (c == nil) != (tc.name == "missing") {
				t.Fatal(c, err)
			}
			if c == nil {
				return
			}
			if tc.name == "minimal" {
				if c.State.Health.Status != "" || len(c.Config.Labels) != 0 {
					t.Fatal(c)
				}
				return
			}
			if c.ID != "instance" || c.Image != "sha256:img" || c.Config.Image != "repo:latest" || !c.State.Running || c.State.Health.Status != "healthy" {
				t.Fatal(c)
			}
			for key, want := range map[string]string{"config-hash": "hash", "project": "project", "service": "service", "project.config_files": "/fixture/compose.yml"} {
				if c.Config.Labels["com.docker.compose."+key] != want {
					t.Fatal(c.Config.Labels)
				}
			}
		})
	}
}

func TestDockerInspectionNeedsTheCLI(t *testing.T) {
	old := dockerCommand
	t.Cleanup(func() { dockerCommand = old })
	missing := filepath.Join(t.TempDir(), "missing")
	dockerCommand = func(args ...string) *exec.Cmd { return exec.Command(missing, args...) }
	if _, err := inspectOne(t.Context(), "worker"); !errors.Is(err, os.ErrNotExist) {
		t.Error("missing CLI treated as absent container", err)
	}
	if _, err := imageID(t.Context(), "repo:v2"); !errors.Is(err, os.ErrNotExist) {
		t.Error("missing CLI treated as absent image", err)
	}
}

func TestDockerImageCommands(t *testing.T) {
	root := fakeDocker(t, `
case "$1" in
 image) if test "$5" = repo:v1; then echo sha256:abc; else echo 'Error: No such image' >&2; exit 1;fi ;;
 inspect) echo '[{"Image":"active"}]' ;;
 tag) echo 'No such image: gone' >&2; exit 1 ;;
 rmi) echo 'image is being used by running container' >&2; exit 1 ;;
esac`)
	if id, err := imageID(t.Context(), "repo:v1"); err != nil || id != "sha256:abc" {
		t.Fatal(id, err)
	}
	if id, err := imageID(t.Context(), "repo:v2"); err != nil || id != "" {
		t.Fatal(id, err)
	}
	c := workerOrder("first", "v2")
	c.Record["previous_image_ref"], c.Record["previous_image_id"] = "repo:latest", "gone"
	e := configuredEngine(false)
	if err := c.keepPrevious(t.Context(), e); err == nil {
		t.Fatal("tag failure ignored")
	} else {
		requireText(t, err.Error(), "docker tag", "No such image: gone")
	}
	c.Record["stale_image_id"], c.Record["target_image_id"] = "retained", "other"
	e.cleanDeployment(t.Context(), c)
	requireText(t, readTrace(t, root), "tag gone repo:previous|", "rmi retained|", "rmi other|")
}

func TestDockerLogs(t *testing.T) {
	root := fakeDocker(t, `echo 'out line'; echo 'err line' >&2`)
	e := configuredEngine(false)
	out, err := docker(t.Context(), queryTimeout, nil, "logs", "--tail", "10", e.container)
	if err != nil || out != "out line\nerr line" {
		t.Fatal(out, err)
	}
	requireText(t, readTrace(t, root), "logs --tail 10 "+e.container+"|")
	out, err = e.compose(t.Context(), queryTimeout, "v2", "logs", "worker")
	if err != nil || out != "out line\nerr line" {
		t.Fatal(out, err)
	}
}

func TestDockerLoginDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, config, want string }{
		{"auth", `{"auths":{"fixture.invalid":{"auth":"fixture-secret"}}}`, "1 registry login(s)"},
		{"store", `{"credsStore":"fixture-store"}`, "credential helper"},
		{"helpers", `{"credHelpers":{"fixture.invalid":"fixture-helper"}}`, "credential helper"},
		{"missing", "", "no Docker login file"},
		{"malformed", `{"auths":"fixture-invalid"}`, "Docker login file is unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "")
			t.Setenv("NODE_MANAGER_NODE_KEY", "")
			logs := daemonStartupLog(t, tc.config)
			requireText(t, logs, tc.want)
			if strings.Contains(logs, "fixture-") || strings.Contains(logs, "fixture.invalid") {
				t.Fatal("registry details exposed")
			}
		})
	}
}
