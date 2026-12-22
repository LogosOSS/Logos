package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Intercept individual operations while keeping the fixture's image and tag state.
func deploymentCommand(t *testing.T, hook func([]string) *exec.Cmd) {
	t.Helper()
	previous := dockerCommand
	t.Cleanup(func() { dockerCommand = previous })
	dockerCommand = func(args ...string) *exec.Cmd {
		if cmd := hook(args); cmd != nil {
			return cmd
		}
		return previous(args...)
	}
}

func deploymentFailure(reason string) *exec.Cmd {
	return exec.Command("/bin/sh", "-c", `echo "$1" >&2; exit 1`, "fixture", reason)
}

func deploymentLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := log.Writer()
	t.Cleanup(func() { log.SetOutput(old) })
	t.Setenv("NODE_MANAGER_LOG_LEVEL", "INFO")
	var output bytes.Buffer
	log.SetOutput(&output)
	return &output
}

type workerImageCase struct {
	name, outcome, failure, running, previous, removed string
}

func TestWorkerDeploymentImages(t *testing.T) {
	for _, tc := range []workerImageCase{
		{"healthy", "succeeded", "", "new", "old", "ancient"},
		{"unhealthy", "rolled_back", "verify_failed", "old", "old", "ancient new"},
		{"crash", "rolled_back", "verify_failed", "old", "old", "ancient new"},
		{"restart", "rolled_back", "verify_failed", "old", "old", "ancient new"},
		{"up rejected", "failed", "swap_failed", "old", "old", "ancient new"},
		{"up removed", "rolled_back", "swap_failed", "old", "old", "ancient new"},
		{"pull denied", "failed", "pull_failed", "old", "ancient", ""},
		{"missing tag", "failed", "pull_failed", "old", "ancient", ""},
		{"unchanged", "unchanged", "", "old", "ancient", ""},
		{"stopped", "succeeded", "", "old", "ancient", ""},
		{"first crash", "failed", "verify_failed", "new", "", ""},
		{"first install", "succeeded", "", "new", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerFixture(t)
			c := workerOrder("order", "v2")
			first := strings.HasPrefix(tc.name, "first")
			if first {
				f.put(t, "running", "")
				f.put(t, "tags/latest", "")
				f.put(t, "layers/old", "")
			} else {
				f.put(t, "tags/previous", "ancient")
				f.put(t, "layers/ancient", "present")
			}
			switch tc.name {
			case "pull denied":
				t.Setenv("PULL_ERROR", "unauthorized")
			case "missing tag":
				t.Setenv("PULL_ERROR", "manifest unknown")
			case "unchanged", "stopped":
				t.Setenv("RELEASE", "old")
				c.Record["tag"] = "latest"
			case "unhealthy":
				t.Setenv("REJECT", "true")
				c.Record["tag"] = "latest"
			}
			tc.checkImages(t, f, c)
		})
	}
}

func (tc workerImageCase) inspect(t *testing.T, f workerFixture, starts int) *exec.Cmd {
	t.Helper()
	switch f.read(t, "running") {
	case "":
		return deploymentFailure("No such container")
	case "old":
		if tc.name == "stopped" && starts == 0 {
			return exec.Command("/bin/echo", `[{"Id":"container-old","Image":"old","Config":{"Image":"repo:latest"},"State":{"Status":"exited","Running":false}}]`)
		}
	case "new":
		switch tc.name {
		case "crash", "first crash":
			return exec.Command("/bin/echo", `[{"Id":"container-new","Image":"new","State":{"Status":"exited","ExitCode":1}}]`)
		case "restart":
			return exec.Command("/bin/echo", `[{"Id":"container-new","Image":"new","RestartCount":1,"State":{"Status":"running","Running":true,"Health":{"Status":"healthy"}}}]`)
		}
	}
	return nil
}

// A moved tag can leave an image on disk without any tag pointing to it.
func checkWorkerInventory(t *testing.T, f workerFixture, images, unnamed []string) {
	t.Helper()
	names := map[string]bool{}
	for _, dir := range []string{"tags", "layers"} {
		entries, err := os.ReadDir(filepath.Join(f.root, dir))
		if err != nil {
			t.Fatal(err)
		}
		var present, dangling []string
		for _, entry := range entries {
			value := f.read(t, filepath.Join(dir, entry.Name()))
			if value == "" {
				continue
			}
			if dir == "tags" {
				names[value] = true
				continue
			}
			present = append(present, entry.Name())
			if !names[entry.Name()] {
				dangling = append(dangling, entry.Name())
			}
		}
		if dir == "layers" && (!slices.Equal(present, images) || !slices.Equal(dangling, unnamed)) {
			t.Fatalf("images %v, unnamed %v, want %v and %v", present, dangling, images, unnamed)
		}
	}
}

func (tc workerImageCase) checkImages(t *testing.T, f workerFixture, c change) {
	t.Helper()
	first := strings.HasPrefix(tc.name, "first")
	var removed []string
	var starts int
	deploymentCommand(t, func(args []string) *exec.Cmd {
		switch args[0] {
		case "inspect":
			if len(removed) > 0 {
				t.Fatal("inspection after removal")
			}
			return tc.inspect(t, f, starts)
		case "compose":
			if slices.Contains(args, "pull") && !first {
				f.check(t, "tags/previous", "ancient")
			}
			if slices.Contains(args, "up") {
				starts++
				f.check(t, "tags/previous", tc.previous)
				if starts == 1 && strings.HasPrefix(tc.name, "up ") {
					if tc.name == "up removed" {
						f.put(t, "running", "")
					}
					return deploymentFailure("could not create container")
				}
				if starts > 1 && (!slices.Contains(args, "--force-recreate") || !slices.Contains(args, "never")) {
					t.Fatal(args)
				}
			}
		case "logs":
			if starts != 1 {
				t.Fatal("logs captured after rollback")
			}
			return exec.Command("/bin/echo", "model import failed")
		case "rmi":
			r := savedDrain(t, c)
			if r["phase"] != "done" || r["outcome"] != tc.outcome {
				t.Fatal(r)
			}
			removed = append(removed, args[1])
		}
		return nil
	})
	output := deploymentLog(t)
	r := f.run(t, c, tc.outcome)
	if r["phase"] != "done" || r.stringValue("failure") != tc.failure || strings.Join(removed, " ") != tc.removed {
		t.Fatal(r, removed)
	}
	f.check(t, "running", tc.running)
	f.check(t, "tags/previous", tc.previous)
	images := []string{tc.running}
	if tc.previous != "" && tc.previous != tc.running {
		images = append(images, tc.previous)
	}
	slices.Sort(images)
	checkWorkerInventory(t, f, images, nil)
	if first && r["previous_image_id"] != nil {
		t.Fatal(r)
	}
	if tc.outcome == "rolled_back" && starts != 2 {
		t.Fatal(starts)
	}
	tc.checkEvents(t, f, r, starts, output.String())
}

func (tc workerImageCase) checkEvents(t *testing.T, f workerFixture, r Record, starts int, output string) {
	t.Helper()
	var phases []string
	for _, event := range snapshot(r)["events"].([]map[string]string) {
		phases = append(phases, event["phase"])
	}
	switch tc.name {
	case "healthy":
		if r["failure"] != nil || r["target_image_id"] != "new" || r["previous_image_id"] != "old" || r["stale_image_id"] != "ancient" || strings.Join(phases, " ") != "pulling draining swapping verifying done" {
			t.Error(r)
		}
		if !strings.Contains(output, "Deployment order: clean-up finished, removed ancient") {
			t.Error(output)
		}
	case "unchanged", "stopped":
		if r["previous_container_id"] != "container-old" || slices.Contains(phases, "verifying") != (tc.name == "stopped") || strings.Contains(f.read(t, "trace"), "\ntag ") {
			t.Fatal(r)
		}
	case "pull denied", "missing tag":
		if starts != 0 || strings.Contains(f.read(t, "trace"), "\ntag ") {
			t.Fatal(r)
		}
		if tc.name == "pull denied" && (!strings.Contains(r.stringValue("message"), "unauthorized") || !strings.Contains(output, "clean-up finished, nothing removed")) {
			t.Error(r["message"], output)
		}
	case "unhealthy":
		f.check(t, "tags/latest", "old")
		if !strings.Contains(r.stringValue("message"), "unhealthy") {
			t.Fatal(r)
		}
	case "up rejected":
		if starts != 1 || !strings.Contains(r.stringValue("message"), "still running") {
			t.Fatal(r)
		}
	case "crash", "first crash":
		if r["failure_logs"] != "model import failed" || !strings.Contains(r.stringValue("message"), "exited with code 1") || tc.name == "first crash" && !strings.Contains(r.stringValue("message"), "no previous version") {
			t.Fatal(r)
		}
	case "restart":
		if !strings.Contains(r.stringValue("message"), "restarted") {
			t.Fatal(r)
		}
	}
}

func TestWorkerDeploymentCleanup(t *testing.T) {
	for _, mode := range []string{"already current", "same rejected image", "previous without container", "single tag", "extra tag", "inspection failed", "removal failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkerFixture(t)
			c := workerOrder("order", "v2")
			f.put(t, "tags/previous", "ancient")
			f.put(t, "layers/ancient", "present")
			want, remove := "succeeded", "ancient"
			switch mode {
			case "already current", "same rejected image":
				f.put(t, "tags/previous", "new")
				remove = ""
				if mode == "same rejected image" {
					t.Setenv("REJECT", "true")
					want, remove = "rolled_back", "new"
				}
			case "previous without container":
				want = "rolled_back"
				c.Record["phase"], c.Record["outcome"] = "done", want
				c.Record["target_image_id"], c.Record["previous_image_id"], c.Record["stale_image_id"] = "old", "old", "ancient"
				if err := c.save(); err != nil {
					t.Fatal(err)
				}
				f.put(t, "running", "")
			case "single tag", "extra tag":
				f.put(t, "tags/v0", "ancient")
				if mode == "extra tag" {
					f.put(t, "tags/older", "ancient")
				}
			case "inspection failed":
				remove = ""
			}
			var calls []string
			deploymentCommand(t, func(args []string) *exec.Cmd {
				if args[0] == "inspect" && c.Record["phase"] == "done" {
					if mode == "previous without container" {
						return deploymentFailure("No such container")
					}
					if mode == "inspection failed" {
						return deploymentFailure("engine unavailable")
					}
				}
				if args[0] == "rmi" {
					calls = append(calls, args[1])
					if mode == "removal failed" {
						return deploymentFailure("engine unavailable")
					}
				}
				return nil
			})
			output := deploymentLog(t)
			r := f.run(t, c, want)
			if strings.Join(calls, " ") != remove {
				t.Error("removal attempts", calls, "want", remove)
			}
			if mode == "already current" && (r["stale_image_id"] != "new" || f.read(t, "running") != "new") {
				t.Fatal(r)
			}
			f.check(t, "layers/old", "present")
			switch mode {
			case "extra tag", "removal failed", "inspection failed":
				f.check(t, "layers/ancient", "present")
				if mode != "extra tag" && !strings.Contains(output.String(), "clean-up failed") {
					t.Error(output.String())
				}
			case "single tag":
				f.check(t, "tags/v0", "")
				f.check(t, "layers/ancient", "")
			case "same rejected image":
				f.check(t, "layers/new", "")
			case "previous without container":
				f.check(t, "layers/ancient", "")
			}
		})
	}
}

func TestWorkerDeploymentDrainBypass(t *testing.T) {
	for _, enabled := range []string{"false", "true"} {
		t.Run(enabled, func(t *testing.T) {
			f := newWorkerFixture(t)
			t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "https://control.invalid/")
			t.Setenv("NODE_MANAGER_DRAIN_ENABLED", enabled)
			if enabled == "false" {
				t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
			}
			prev := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = prev })
			http.DefaultTransport = maintenanceTransport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected maintenance call"); return nil, nil })
			r := f.run(t, workerOrder("order", "v2"), "succeeded")
			if r["cordoned_at"] != nil || !slices.Equal(drainNotes(r), []string{"pulled repo:v2 (new)"}) || strings.Contains(releaseNotes(r), "draining skipped") != (enabled == "true") {
				t.Fatal(r)
			}
		})
	}
}

func TestWorkerRollbackAttempts(t *testing.T) {
	for _, mode := range []string{"recovers", "exhausted", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWorkerFixture(t)
				c := workerOrder("order", "v2")
				f.put(t, "tags/previous", "ancient")
				f.put(t, "layers/ancient", "present")
				t.Setenv("REJECT", "true")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				var attempts []time.Duration
				deploymentCommand(t, func(args []string) *exec.Cmd {
					if slices.Contains(args, "--force-recreate") {
						attempts = append(attempts, time.Since(start))
						if mode == "exhausted" {
							return deploymentFailure("no space left on device")
						}
						if len(attempts) == 1 {
							if mode == "interrupted" {
								time.AfterFunc(time.Second, cancel)
							}
							return deploymentFailure("container name is already in use")
						}
					}
					return nil
				})
				err := f.engine.deploy(ctx, c)
				r := savedDrain(t, c)
				if mode == "interrupted" {
					if !errors.Is(err, context.Canceled) || r["phase"] != "rolling_back" || len(attempts) != 1 || time.Since(start) != time.Second {
						t.Fatal(err, r, attempts)
					}
					r = f.run(t, change{c.directory, r}, "rolled_back")
					if r["failure"] != "verify_failed" {
						t.Fatal(r)
					}
					f.check(t, "running", "old")
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				expected := []time.Duration{0, 5 * time.Second}
				if mode == "exhausted" {
					expected = append(expected, 15*time.Second)
					if r["outcome"] != "failed" || r["failure"] != "rollback_failed" || !strings.Contains(r.stringValue("message"), "no space left") || !strings.Contains(r.stringValue("message"), "after 3 attempts") {
						t.Error(r)
					}
					if strings.Contains(f.read(t, "trace"), "rmi ") {
						t.Fatal("removed image after failed rollback")
					}
					for _, id := range []string{"old", "ancient", "new"} {
						f.check(t, "layers/"+id, "present")
					}
					f.check(t, "tags/previous", "old")
					f.check(t, "tags/v2", "new")
					checkWorkerInventory(t, f, []string{"ancient", "new", "old"}, []string{"ancient"})
				} else {
					if r["outcome"] != "rolled_back" {
						t.Fatal(r)
					}
					f.check(t, "running", "old")
				}
				if !slices.Equal(attempts, expected) {
					t.Errorf("attempts at %v, want %v", attempts, expected)
				}
			})
		})
	}
}

func TestWorkerRestartInSwap(t *testing.T) {
	for _, stop := range []string{"pull", "tag", "up", "after up"} {
		t.Run(stop, func(t *testing.T) {
			f := newWorkerFixture(t)
			c := workerOrder("order", "v2")
			f.put(t, "tags/previous", "ancient")
			f.put(t, "layers/ancient", "present")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			interrupted := false
			deploymentCommand(t, func(args []string) *exec.Cmd {
				if !interrupted && (slices.Contains(args, stop) || stop == "after up" && args[0] == "inspect" && f.read(t, "running") == "new") {
					interrupted = true
					cancel()
					return deploymentFailure("interrupted")
				}
				return nil
			})
			if err := f.engine.deploy(ctx, c); err == nil || !interrupted {
				t.Fatal("did not stop", err)
			}
			r := savedDrain(t, c)
			if r["outcome"] != nil {
				t.Fatal(r)
			}
			if stop == "pull" {
				if r["phase"] != "pulling" {
					t.Fatal(r)
				}
			} else if r["phase"] != "swapping" || r["stale_image_id"] != "ancient" {
				t.Fatal(r)
			}
			if strings.Contains(f.read(t, "trace"), "rmi ") {
				t.Fatal("cleaned unfinished deployment")
			}
			restarted := f.run(t, change{c.directory, r}, "succeeded")
			if restarted["new_container_id"] != "container-new" {
				t.Fatal(restarted)
			}
			trace := f.read(t, "trace")
			if strings.Count(trace, " up ") != 1 || strings.Count(trace, "rmi ancient") != 1 {
				t.Fatal(trace)
			}
			f.check(t, "tags/previous", "old")
			f.check(t, "running", "new")
			f.check(t, "layers/ancient", "")
			f.check(t, "layers/old", "present")
			f.check(t, "layers/new", "present")
		})
	}
}

func TestWorkerPreviousNameSurvivesConsecutiveOrders(t *testing.T) {
	f := newWorkerFixture(t)
	f.put(t, "tags/previous", "ancient")
	f.put(t, "layers/ancient", "present")
	t.Setenv("PULL_ERROR", "unauthorized")
	f.run(t, workerOrder("denied", "v2"), "failed")
	t.Setenv("PULL_ERROR", "")
	t.Setenv("RELEASE", "old")
	f.run(t, workerOrder("repeat", "latest"), "unchanged")
	f.check(t, "tags/previous", "ancient")
	if trace := f.read(t, "trace"); strings.Contains(trace, "\ntag ") || strings.Contains(trace, "rmi ") {
		t.Fatal(trace)
	}
}

func TestWorkerInterruptedBeforePull(t *testing.T) {
	f := newWorkerFixture(t)
	c := workerOrder("order", "v2")
	if err := f.engine.prepare(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.deployPhase(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	before := f.read(t, "trace")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.engine.deploy(ctx, c); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	saved := savedDrain(t, c)
	if saved["phase"] != "pulling" || saved["outcome"] != nil || f.read(t, "trace") != before || strings.Contains(before, " pull ") {
		t.Fatal(saved, before)
	}
	f.run(t, change{c.directory, saved}, "succeeded")
}

func TestWorkerCleanupShortensImageNames(t *testing.T) {
	f := newWorkerFixture(t)
	id := "sha256:" + strings.Repeat("2", 64)
	f.put(t, "tags/previous", id)
	f.put(t, "layers/"+id, "present")
	output := deploymentLog(t)
	f.run(t, workerOrder("order", "v2"), "succeeded")
	if !strings.Contains(output.String(), "Deployment order: clean-up finished, removed 222222222222\n") || !strings.Contains(f.read(t, "trace"), "rmi "+id+"|") {
		t.Fatal(output.String())
	}
}
