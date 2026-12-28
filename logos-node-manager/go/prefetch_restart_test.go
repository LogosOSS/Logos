package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
)

const crashTagEnv = "LOGOS_TEST_PREFETCH_CRASH_TAG"

// Run the fake client in a child so a forced stop bypasses every defer.
func TestEarlyDownloadCrash(t *testing.T) {
	if tag := os.Getenv(crashTagEnv); tag != "" {
		root := os.Getenv("NODE_MANAGER_PROJECT_DIR")
		if root == "" || os.Getenv("TRACE") != filepath.Join(root, "trace") {
			t.Fatal("missing fixture")
		}
		dockerCommand = func(args ...string) *exec.Cmd {
			if (args[0] == "tag" || args[0] == "rmi") && args[len(args)-1] == "repo:"+tag {
				p, err := os.FindProcess(os.Getpid())
				if err != nil {
					t.Fatal(err)
				}
				if err = p.Kill(); err != nil {
					t.Fatal(err)
				}
			}
			return exec.Command(filepath.Join(root, "docker"), args...)
		}
		t.Fatal(configuredEngine(false).prefetch(t.Context(), tag))
	}
	for _, tag := range []string{"latest", "v2"} {
		t.Run(tag, func(t *testing.T) {
			f := offlineDaemon(t)
			original := "sha256:" + strings.Repeat("a", 64)
			newID := "sha256:" + strings.Repeat("b", 64)
			f.put(t, "tags/latest", original)
			f.put(t, "running", original)
			t.Setenv("RELEASE", newID)
			cmd := exec.Command(os.Args[0], "-test.run=^TestEarlyDownloadCrash$")
			cmd.Env = append(os.Environ(), crashTagEnv+"="+tag)
			output, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("did not interrupt restoration: %v %s", err, output)
			}
			f.check(t, "tags/"+tag, newID)
			f.check(t, "tags/prefetched", newID)
			synctest.Test(t, func(t *testing.T) {
				startDaemonLoop(t)()
				startDaemonLoop(t)()
			})
			f.check(t, "tags/latest", original)
			f.check(t, "tags/v2", "")
			f.check(t, "tags/prefetched", newID)
			f.check(t, "running", original)
			if strings.Contains(f.read(t, "trace"), " up ") {
				t.Fatal("restoration started a container")
			}
		})
	}
}

func TestPrefetchRecoveryVerifiesCurrentOwner(t *testing.T) {
	for _, tc := range []string{"restored", "new tag owner", "changed compose", "adopted", "other tag same image", "transient", "missing previous", "invalid marker", "missing previous field"} {
		t.Run(tc, func(t *testing.T) {
			f := offlineDaemon(t)
			original := "sha256:" + strings.Repeat("a", 64)
			pulled := "sha256:" + strings.Repeat("b", 64)
			f.put(t, "tags/latest", pulled)
			f.put(t, "running", original)
			record := prefetchRestore{Tag: "latest", Reference: "repo:latest", Previous: &original, Pulled: pulled}
			want := pulled
			manual := false
			switch tc {
			case "restored":
				f.put(t, "tags/latest", original)
				want = original
			case "new tag owner":
				want = "sha256:" + strings.Repeat("c", 64)
				f.put(t, "tags/latest", want)
			case "changed compose":
				record.Reference = "previous-repo:latest"
			case "adopted":
				f.put(t, "running", pulled)
			case "other tag same image":
				f.put(t, "running", pulled)
				f.put(t, "running-tag", "v2")
				want = original
			case "missing previous field":
				record.Previous = nil
				manual = true
			case "invalid marker":
				manual = true
			case "missing previous", "transient":
				command := dockerCommand
				dockerCommand = func(args ...string) *exec.Cmd {
					if args[0] == "tag" {
						if tc == "missing previous" {
							return exec.Command("/bin/sh", "-c", "echo 'No such image' >&2; exit 1")
						}
						return exec.Command("/bin/sh", "-c", "echo 'daemon unavailable' >&2; exit 1")
					}
					return command(args...)
				}
				manual = tc == "missing previous"
			}
			if err := record.save(); err != nil {
				t.Fatal(err)
			}
			if tc == "invalid marker" {
				f.put(t, "state/.prefetch-restore", "{")
			}
			synctest.Test(t, func(t *testing.T) { startDaemonLoop(t)() })
			f.check(t, "tags/latest", want)
			if tc == "transient" {
				if !fileExists(prefetchMarker()) {
					t.Fatal("lost restoration record after a temporary error")
				}
				return
			}
			if fileExists(prefetchMarker()) {
				t.Error("left an active restoration record")
			}
			files, err := filepath.Glob(prefetchMarker() + ".manual-*")
			if err != nil || (len(files) == 1) != manual {
				t.Fatalf("manual evidence: %v %v", files, err)
			}
			trace := f.read(t, "trace")
			if tc != "other tag same image" && tc != "missing previous" && (strings.Contains(trace, "tag ") || strings.Contains(trace, "rmi ")) {
				t.Fatal(trace)
			}
			if strings.Contains(trace, " up ") || strings.Contains(trace, " pull ") {
				t.Fatal("recovery deployed the worker")
			}
		})
	}
}

func TestPrefetchRestoreStorageFailureUndoesPull(t *testing.T) {
	f := newWorkerFixture(t)
	f.put(t, "state", "not a directory")
	err := f.engine.prefetch(t.Context(), "latest")
	if err == nil || !strings.Contains(err.Error(), "could not be recorded") {
		t.Fatal(err)
	}
	f.check(t, "running", "old")
	f.check(t, "tags/latest", "old")
	f.check(t, "tags/prefetched", "")
}

func TestPrefetchRemovedReleaseRetainsPreviousImage(t *testing.T) {
	f := newWorkerFixture(t)
	command := dockerCommand
	dockerCommand = func(args ...string) *exec.Cmd {
		if args[0] == "compose" && strings.Contains(strings.Join(args, " "), " pull ") {
			return exec.Command("/bin/sh", "-c", `: > "$NODE_MANAGER_PROJECT_DIR/tags/latest"`)
		}
		return command(args...)
	}
	err := f.engine.prefetch(t.Context(), "latest")
	if err == nil || !strings.Contains(err.Error(), "missing after its pull") {
		t.Fatal(err)
	}
	f.check(t, "tags/latest", "old")
	f.check(t, "running", "old")
}
