package main

import (
	"context"
	"crypto/sha256"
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

// Model the carrier container as a marker. Refuse a duplicate name so a
// successful retry also proves the stale container was removed first.
func bundleFixture(t *testing.T) workerFixture {
	t.Helper()
	root := fakeDocker(t, `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$1" in
 pull) if test -n "$PULL_PROBLEM"; then echo "$PULL_PROBLEM" >&2; exit 1; fi ;;
 image) printf '%s\n' "$BUNDLE_LABELS" ;;
 rm) rm -f "$3" ;;
 create)
    test ! -f "$5"
    if test "$BUNDLE_STEP" = create; then echo boom >&2; exit 1; fi
    : > "$5" ;;
 cp)
    test -f "${2%%:*}"
    case "$BUNDLE_STEP" in
      missing) echo "Could not find the file /compose/worker.yml in container" >&2; exit 1 ;;
      copy) echo boom >&2; exit 1 ;;
      full) echo partial > "$3"; echo "no space left on device" >&2; exit 1 ;;
      blocked) echo partial > "$3"; : > copying; exec sleep 30 ;;
      link) ln -sf "$NODE_MANAGER_PROJECT_DIR/bundle" "$3" ;;
      *) cat bundle > "$3" ;;
    esac ;;
 *) exit 2 ;;
esac`)
	t.Setenv("BUNDLE_LABELS", `{"io.logos.compose-bundle":"1"}`)
	t.Setenv("PULL_PROBLEM", "")
	t.Setenv("BUNDLE_STEP", "")
	t.Setenv("NODE_MANAGER_ENV_FILE", filepath.Join(root, ".env"))
	f := workerFixture{root, configuredEngine(false)}
	f.bundled(t, true)
	f.put(t, "bundle", "services: {}\n")
	return f
}

func checkBundleFiles(t *testing.T, id string, want ...string) {
	t.Helper()
	if fileExists(filepath.Join(os.Getenv("NODE_MANAGER_PROJECT_DIR"), "nm-compose-"+id)) {
		t.Fatal("carrier still exists")
	}
	entries, err := os.ReadDir(filepath.Join(stateDirectory(), "compose", id))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range entries {
		got = append(got, item.Name())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("bundle files %v, want %v", got, want)
	}
}

func TestBundleSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		enabled    bool
	}{
		{"true", "NODE_MANAGER_COMPOSE_FROM_TAG=true", true},
		{"quoted", `NODE_MANAGER_COMPOSE_FROM_TAG="1"`, true},
		{"false", "NODE_MANAGER_COMPOSE_FROM_TAG=false", false},
		{"empty", "NODE_MANAGER_COMPOSE_FROM_TAG=", false},
		{"other", "OTHER=true", false},
		{"absent", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := bundleFixture(t)
			if tc.line != "" {
				f.put(t, ".env", tc.line)
			} else if err := os.Remove(f.engine.envFile); err != nil {
				t.Fatal(err)
			}
			path, _, err := f.engine.fetchBundle(t.Context(), "run", "v2")
			if err != nil || (path != "") != tc.enabled {
				t.Fatal(path, err)
			}
			trace := f.read(t, "trace")
			if tc.enabled && !strings.HasPrefix(trace, "pull ghcr.io/logososs/logos-node-manager:v2|") || !tc.enabled && trace != "" {
				t.Fatal(trace)
			}
		})
	}
}

func TestBundleFetchRetryAndRollbackSource(t *testing.T) {
	f := bundleFixture(t)
	f.put(t, "nm-compose-run", "stale")
	path, digest, err := f.engine.fetchBundle(t.Context(), "run", "v2")
	if err != nil || path != filepath.Join(stateDirectory(), "compose", "run", "worker.yml") || digest != fmt.Sprintf("%x", sha256.Sum256([]byte("services: {}\n"))) {
		t.Fatal(path, digest, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "services: {}\n" {
		t.Fatal(string(raw), err)
	}
	trace := strings.Split(f.read(t, "trace"), "\n")
	expected := []string{"pull registry.example/logos/logos-node-manager:v2|", "image inspect ", "rm -f nm-compose-run|", "create --pull never --name nm-compose-run ", "cp nm-compose-run:/compose/worker.yml ", "rm -f nm-compose-run|"}
	if len(trace) != len(expected) {
		t.Fatal(trace)
	}
	for i, prefix := range expected {
		if !strings.HasPrefix(trace[i], prefix) {
			t.Fatal(trace[i], prefix)
		}
	}
	checkBundleFiles(t, "run", "worker.yml")
	f.put(t, "bundle", "services:\n  changed: {}\n")
	next, hash, err := f.engine.fetchBundle(t.Context(), "run", "v2")
	if err != nil || next != path || hash == digest {
		t.Fatal(next, hash, err)
	}
	checkBundleFiles(t, "run", "worker.yml")
	current := "state/compose/.current/worker.yml"
	if fileExists(filepath.Join(f.root, current)) {
		t.Fatal("remembered before success")
	}
	c := workerOrder("run", "v2")
	c.Record["compose_file"] = path
	if err := c.finish("succeeded", "", ""); err != nil {
		t.Fatal(err)
	}
	f.check(t, current, "services:\n  changed: {}")
	if err := workerOrder("host", "v3").finish("succeeded", "", ""); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(f.root, current)) {
		t.Fatal("host deploy retained previous bundle")
	}
}

func TestBundleSeparateCoreAndManager(t *testing.T) {
	f := bundleFixture(t)
	t.Setenv("NODE_MANAGER_KIND", "core")
	for _, tc := range []struct {
		self     bool
		id, file string
	}{{true, "self-run", "deployer.yml"}, {false, "run", "core.yaml"}} {
		path, _, err := configuredEngine(tc.self).fetchBundle(t.Context(), "run", "v2")
		if err != nil || path != filepath.Join(stateDirectory(), "compose", tc.id, tc.file) {
			t.Fatal(path, err)
		}
		trace := f.read(t, "trace")
		if !strings.Contains(trace, "--name nm-compose-"+tc.id+" ") || !strings.Contains(trace, "cp nm-compose-"+tc.id+":/compose/"+tc.file+" ") {
			t.Fatal(trace)
		}
		checkBundleFiles(t, tc.id, tc.file)
	}
}

func TestBundlePullAndLabels(t *testing.T) {
	for _, tc := range []struct{ name, problem, labels, want string }{
		{"classic", "manifest for repo:v2 not found: manifest unknown", "", ""},
		{"containerd", `failed to resolve reference "repo:v2": repo:v2: not found`, "", ""},
		{"unauthorized", "unauthorized: authentication required", "", "could not be downloaded"},
		{"permission", `failed to resolve reference "repo:v2": pull access denied, insufficient_scope`, "", "could not be downloaded"},
		{"network", "dial tcp: lookup registry.example: no such host", "", "could not be downloaded"},
		{"cli", "docker: command not found", "", "could not be downloaded"},
		{"full", "no space left on device", "", "could not be downloaded"},
		{"null", "", "null", ""},
		{"empty", "", "{}", ""},
		{"unrelated", "", `{"other":"1"}`, ""},
		{"layout", "", `{"io.logos.compose-bundle":"2"}`, "layout 2"},
		{"malformed", "", "{", "unexpected end"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := bundleFixture(t)
			t.Setenv("PULL_PROBLEM", tc.problem)
			t.Setenv("BUNDLE_LABELS", tc.labels)
			path, hash, err := f.engine.fetchBundle(t.Context(), "run", "v2")
			if path != "" || hash != "" || (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatal(path, hash, err)
			}
			if tc.name == "layout" && !strings.Contains(err.Error(), "Update the node manager") {
				t.Fatal(err)
			}
			trace := strings.Split(f.read(t, "trace"), "\n")
			if !strings.HasPrefix(trace[0], "pull ") || tc.problem != "" && len(trace) != 1 || tc.problem == "" && (len(trace) != 2 || !strings.HasPrefix(trace[1], "image inspect ")) {
				t.Fatal(trace)
			}
		})
	}
}

func TestBundleRejectsInvalidFilesAndCleansUp(t *testing.T) {
	for _, tc := range []struct {
		step   string
		size   int
		reason string
	}{
		{"empty", 0, "empty or too large"},
		{"limit", 1 << 20, ""},
		{"large", 1<<20 + 1, "empty or too large"},
		{"link", 1, "regular file"},
		{"create", 1, "boom"},
		{"copy", 1, "boom"},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := bundleFixture(t)
			t.Setenv("BUNDLE_STEP", tc.step)
			f.put(t, "bundle", strings.Repeat("x", tc.size))
			path, hash, err := f.engine.fetchBundle(t.Context(), "run", "v2")
			if tc.reason == "" {
				if err != nil || path == "" || hash == "" {
					t.Fatal(path, hash, err)
				}
				checkBundleFiles(t, "run", "worker.yml")
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.reason) || path != "" || hash != "" {
				t.Fatal(path, hash, err)
			}
			checkBundleFiles(t, "run")
		})
	}
}

func TestBundleSelfFallbackOnlyForMissingFile(t *testing.T) {
	for _, step := range []string{"missing", "cli", "full", "blocked"} {
		t.Run(step, func(t *testing.T) {
			f := bundleFixture(t)
			f.engine.self = true
			f.put(t, "state/compose/self-run/worker.yml", "previous")
			t.Setenv("BUNDLE_STEP", step)
			ctx := t.Context()
			switch step {
			case "cli":
				command := dockerCommand
				dockerCommand = func(args ...string) *exec.Cmd {
					if args[0] == "cp" {
						return exec.Command(filepath.Join(f.root, "missing"))
					}
					return command(args...)
				}
			case "blocked":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Second)
				defer cancel()
			}
			path, hash, err := f.engine.fetchBundle(ctx, "run", "v2")
			if path != "" || hash != "" || (err == nil) != (step == "missing") {
				t.Fatal(path, hash, err)
			}
			if step == "blocked" && (!errors.Is(err, context.DeadlineExceeded) || !fileExists(filepath.Join(f.root, "copying"))) {
				t.Fatal("did not time out during copy", err)
			}
			if step == "full" && !strings.Contains(err.Error(), "no space left on device") {
				t.Fatal(err)
			}
			if step == "cli" && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			checkBundleFiles(t, "self-run", "worker.yml")
			f.check(t, "state/compose/self-run/worker.yml", "previous")
			if step == "missing" {
				f.engine.self = false
				if _, _, err = f.engine.fetchBundle(t.Context(), "run", "v2"); err == nil || !strings.Contains(err.Error(), "could not be copied") {
					t.Fatal(err)
				}
				checkBundleFiles(t, "run")
			}
		})
	}
}
