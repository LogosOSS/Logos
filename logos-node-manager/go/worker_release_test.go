package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDocker runs this script in a private directory. Tag files hold image IDs.
// Layer markers survive a moved tag until the image is removed. Removing
// by ID fails if an extra tag or the running container keeps the image.
const releaseCommands = `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$1" in
  pull)
    if test -n "$BUNDLE_ERROR"; then echo "$BUNDLE_ERROR" >&2; exit 1; fi ;;
  create|rm|logs) ;;
  cp) cp bundle "$3" ;;
  image)
    case "$4" in
      *Config.Labels*) echo '{"io.logos.compose-bundle":"1"}' ;;
      *) if test -s "tags/${5#repo:}"; then cat "tags/${5#repo:}"; else echo 'No such image' >&2; exit 1; fi ;;
    esac ;;
  inspect)
    id=$(cat running)
    health=healthy
    if test "$id" = new && test "$REJECT" = true; then health=unhealthy; fi
    printf '[{"Id":"container-%s","Image":"%s","Config":{"Image":"repo:%s"},"State":{"Running":true,"Status":"running","Health":{"Status":"%s"}}}]' "$id" "$id" "$(cat running-tag)" "$health" ;;
  tag)
    if test "$3" = repo:prefetched && test "$REFUSE" = tag; then exit 2; fi
    echo "$2" > "tags/${3#repo:}" ;;
  rmi)
    case "$2" in
      repo:*)
        if test "$2" = repo:prefetched && test "$REFUSE" = untag; then exit 2; fi
        id=$(cat "tags/${2#repo:}")
        : > "tags/${2#repo:}"
        if test "$id" != "$(cat running)" && ! grep -Fxq "$id" tags/*; then : > "layers/$id"; fi ;;
      *)
        count=0
        for tag in tags/*; do if test "$(cat "$tag")" = "$2"; then count=$((count+1)); fi; done
        test "$count" -le 1 && test "$(cat running)" != "$2" || exit 2
        for tag in tags/*; do if test "$(cat "$tag")" = "$2"; then : > "$tag"; fi; done
        : > "layers/$2" ;;
    esac ;;
  compose)
    case "$*" in
      *' config -q')
        if test -n "$INVALID"; then echo "$INVALID" >&2; exit 1; fi ;;
      *' config --images '*) echo "repo:$IMAGE_TAG" ;;
      *' pull '*)
        if test -n "$PULL_ERROR"; then printf '%s\n' "$PULL_ERROR" >&2; exit 1; fi
        echo present > "layers/$RELEASE"
        echo "$RELEASE" > "tags/$IMAGE_TAG" ;;
      *' up '*)
        cat "tags/$IMAGE_TAG" > running
        echo "$IMAGE_TAG" > running-tag
        while test "$1" != -f; do shift; done
        cat "$2" >> started ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac`

type workerFixture struct {
	root   string
	engine engine
}

func newWorkerFixture(t *testing.T) workerFixture {
	t.Helper()
	root := fakeDocker(t, releaseCommands)
	for _, key := range []string{"REFUSE", "INVALID", "PULL_ERROR", "BUNDLE_ERROR", "REJECT", "NODE_MANAGER_NODE_KEY", "NODE_MANAGER_DRAIN_ENABLED"} {
		t.Setenv(key, "")
	}
	t.Setenv("RELEASE", "new")
	t.Setenv("NODE_MANAGER_ENV_FILE", filepath.Join(root, ".env"))
	t.Setenv("NODE_MANAGER_COMPOSE_FILE", filepath.Join(root, "host.yml"))
	t.Setenv("NODE_MANAGER_SERVICE", "worker")
	f := workerFixture{root, configuredEngine(false)}
	f.put(t, "tags/latest", "old")
	f.put(t, "layers/old", "present")
	f.put(t, "running", "old")
	f.put(t, "running-tag", "latest")
	f.put(t, "host.yml", "host\n")
	f.put(t, "bundle", "release\n")
	f.bundled(t, false)
	return f
}

func (f workerFixture) put(t *testing.T, name, value string) {
	t.Helper()
	path := filepath.Join(f.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f workerFixture) bundled(t *testing.T, enabled bool) {
	t.Helper()
	f.put(t, ".env", fmt.Sprintf("REGISTRY=registry.example/logos\nNODE_MANAGER_COMPOSE_FROM_TAG=%t\n", enabled))
}

func (f workerFixture) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.root, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func (f workerFixture) check(t *testing.T, name, want string) {
	t.Helper()
	if got := f.read(t, name); got != want {
		t.Errorf("%s = %q, want %q", name, got, want)
	}
}

func workerOrder(id, tag string) change {
	dir := filepath.Join(stateDirectory(), "deployments")
	return change{dir, newRecord(dir, id, tag, "test")}
}

func (f workerFixture) run(t *testing.T, c change, outcome string) Record {
	t.Helper()
	if err := f.engine.deploy(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	r, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil || r == nil || r.stringValue("outcome") != outcome {
		t.Fatalf("expected %s, got %v (%v)", outcome, r, err)
	}
	return r
}

func releaseNotes(r Record) string {
	var notes []string
	for _, ev := range snapshot(r)["events"].([]map[string]string) {
		notes = append(notes, ev["note"])
	}
	return strings.Join(notes, "\n")
}

func TestWorkerEarlyDownloadKeepsTagsAndRunningState(t *testing.T) {
	for _, tc := range []struct{ tag, release, kept string }{
		{"latest", "new", "new"}, {"v2", "new", "new"}, {"latest", "old", ""},
	} {
		t.Run(tc.tag+"-"+tc.release, func(t *testing.T) {
			f := newWorkerFixture(t)
			t.Setenv("RELEASE", tc.release)
			if err := f.engine.prefetch(t.Context(), tc.tag); err != nil {
				t.Fatal(err)
			}
			f.check(t, "running", "old")
			f.check(t, "tags/latest", "old")
			f.check(t, "tags/v2", "")
			f.check(t, "tags/prefetched", tc.kept)
			if strings.Contains(f.read(t, "trace"), " up ") {
				t.Fatal("prefetch started a container")
			}
			if rows, err := listRecords(workerOrder("a", "v2").directory); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
		})
	}
}

func TestWorkerNextDownloadDiscardsUnusedImage(t *testing.T) {
	f := newWorkerFixture(t)
	if err := f.engine.prefetch(t.Context(), "v2"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RELEASE", "newer")
	if err := f.engine.prefetch(t.Context(), "v3"); err != nil {
		t.Fatal(err)
	}
	f.check(t, "tags/prefetched", "newer")
	f.check(t, "tags/latest", "old")
	f.check(t, "tags/v2", "")
	f.check(t, "tags/v3", "")
	f.check(t, "layers/old", "present")
	f.check(t, "layers/new", "")
	f.check(t, "layers/newer", "present")
	calls := f.read(t, "trace")
	drop, replace := strings.Index(calls, "rmi repo:prefetched"), strings.Index(calls, "tag newer repo:prefetched")
	if drop < 0 || drop >= replace {
		t.Fatal("unused image not discarded before retagging", calls)
	}
}

func TestWorkerEarlyDownloadTakeover(t *testing.T) {
	for _, name := range []string{"success", "rollback", "untag fails", "tag moved"} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerFixture(t)
			if err := f.engine.prefetch(t.Context(), "v2"); err != nil {
				t.Fatal(err)
			}
			outcome, running, kept, tag := "succeeded", "new", "", "new"
			switch name {
			case "rollback":
				t.Setenv("REJECT", "true")
				outcome, running, tag = "rolled_back", "old", ""
			case "untag fails":
				t.Setenv("REFUSE", "untag")
				kept = "new"
			case "tag moved":
				t.Setenv("RELEASE", "newer")
				running, kept, tag = "newer", "new", "newer"
			}
			r := f.run(t, workerOrder("deploy", "v2"), outcome)
			f.check(t, "running", running)
			f.check(t, "tags/v2", tag)
			f.check(t, "tags/prefetched", kept)
			if name == "rollback" {
				f.check(t, "layers/new", "")
				f.check(t, "layers/old", "present")
			}
			wasPrefetched := name != "tag moved"
			if notes := releaseNotes(r); strings.Contains(notes, "; it was downloaded early\n") != wasPrefetched {
				t.Fatal(notes)
			}
		})
	}
}

func TestWorkerEarlyDownloadFailureShowsOnlyTheCause(t *testing.T) {
	const problem = "unauthorized: authentication required"
	for _, prefix := range []string{"", "worker Pulling\nworker Error\n", strings.Repeat("pulling layer\r", 40)} {
		f := newWorkerFixture(t)
		t.Setenv("PULL_ERROR", prefix+problem)
		var logs bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logs)
		link := &logosLink{kind: "worker", wake: make(chan struct{}, 1), next: &announcement{"announce", "v2"}}
		started := link.prefetch(t.Context(), f.engine)
		log.SetOutput(previous)
		if !started || link.download == nil || link.download.State != "failed" || link.download.Message != problem {
			t.Errorf("report: %+v", link.download)
		}
		if !strings.Contains(logs.String(), problem) {
			t.Error("missing warning", logs.String())
		}
		f.check(t, "tags/latest", "old")
		f.check(t, "tags/v2", "")
		f.check(t, "tags/prefetched", "")
	}
}

func TestWorkerEarlyDownloadRestoresNameOnTagError(t *testing.T) {
	f := newWorkerFixture(t)
	t.Setenv("REFUSE", "tag")
	if err := f.engine.prefetch(t.Context(), "latest"); err == nil {
		t.Fatal("tag failure ignored")
	}
	f.check(t, "tags/latest", "old")
	f.check(t, "running", "old")
}

func TestWorkerEarlyDownloadRestoresNameWhenStoppedAfterPull(t *testing.T) {
	f := newWorkerFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	command := dockerCommand
	dockerCommand = func(args ...string) *exec.Cmd {
		// Cancel when the pull has moved the release tag but the manager has
		// not yet inspected the downloaded image.
		if args[0] == "image" && args[len(args)-1] == "repo:latest" && f.read(t, "tags/latest") == "new" {
			cancel()
		}
		return command(args...)
	}
	if err := f.engine.prefetch(ctx, "latest"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	f.check(t, "tags/latest", "old")
	f.check(t, "running", "old")
}

func TestWorkerPullErrorWithoutOutput(t *testing.T) {
	fakeDocker(t, "exit 23")
	_, err := docker(t.Context(), queryTimeout, nil, "compose", "pull")
	if err == nil || dockerTail(err, 1) != "exit code 23" {
		t.Fatal(err)
	}
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatal("lost process error")
	}
	if got := dockerTail(context.DeadlineExceeded, 1); got != "the command timed out" {
		t.Fatal(got)
	}
	if got := dockerTail(context.Canceled, 1); got != context.Canceled.Error() {
		t.Fatal(got)
	}
}
