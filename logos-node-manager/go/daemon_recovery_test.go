package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Consume faults only after the new image has started. The real swap and
// recovery code still operate on the fixture's image, tag and layer files.
func failWorkerInspections(t *testing.T, f workerFixture, c change, remaining map[string]int, firstInstall bool) {
	t.Helper()
	previous := dockerCommand
	t.Cleanup(func() { dockerCommand = previous })
	dockerCommand = func(args ...string) *exec.Cmd {
		if args[0] == "inspect" {
			r, err := loadRecord(c.directory, c.stringValue("id"))
			if err != nil {
				t.Fatal(err)
			}
			phase := r.stringValue("phase")
			if firstInstall && f.read(t, "running") == "old" {
				return exec.Command("/bin/sh", "-c", "echo 'No such container' >&2; exit 1")
			}
			if remaining[phase] > 0 && f.read(t, "started") != "" {
				remaining[phase]--
				return exec.Command("/bin/sh", "-c", `echo "inspection failed in $1" >&2; exit 1`, "fixture", phase)
			}
		}
		return previous(args...)
	}
}

// Re-read from disk on every attempt, as the daemon does after a failure.
func runUntilFinished(t *testing.T, f workerFixture, c change) Record {
	t.Helper()
	for range 10 {
		r, err := loadRecord(c.directory, c.stringValue("id"))
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		if r["phase"] == "done" {
			return r
		}
		c.Record = r
		if err := f.engine.deploy(t.Context(), c); err != nil {
			recordError(t.Context(), c, f.engine, err)
		}
	}
	t.Fatal("deployment did not finish")
	return nil
}

func TestDaemonRetriesAreScopedToTheSavedPhase(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		swap, verify, rollback   int
		failPull, firstInstall   bool
		outcome, failure, reason string
		pause                    time.Duration
	}{
		{"after swap", 3, 0, 0, false, false, "rolled_back", "internal_error", "inspection failed in swapping", 30 * time.Second},
		{"verification", 0, 3, 0, false, false, "rolled_back", "internal_error", "inspection failed in verifying", 30 * time.Second},
		{"independent phases", 1, 1, 0, true, false, "succeeded", "", "", 30 * time.Second},
		{"rollback recovers", 0, 3, 2, false, false, "rolled_back", "internal_error", "inspection failed in verifying", 60 * time.Second},
		{"rollback exhausted", 0, 3, 3, false, false, "failed", "rollback_failed", "The rollback failed too", 60 * time.Second},
		{"first install", 0, 3, 0, false, true, "failed", "internal_error", "no previous version", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newWorkerFixture(t)
				c := workerOrder("trial", "v2")
				if err := c.save(); err != nil {
					t.Fatal(err)
				}
				faults := map[string]int{"swapping": tc.swap, "verifying": tc.verify, "rolling_back": tc.rollback}
				failWorkerInspections(t, f, c, faults, tc.firstInstall)
				start := time.Now()
				if tc.failPull {
					if err := f.engine.prepare(t.Context(), c); err != nil {
						t.Fatal(err)
					}
					if err := f.engine.deployPhase(t.Context(), c); err != nil {
						t.Fatal(err)
					}
					if c.stringValue("phase") != "pulling" {
						t.Fatal(c.Record)
					}
					recordError(t.Context(), c, f.engine, errors.New("unexpected pull error"))
				}
				r := runUntilFinished(t, f, c)
				if elapsed := time.Since(start); elapsed != tc.pause {
					t.Errorf("delay across phases = %s, want %s", elapsed, tc.pause)
				}
				for phase, left := range faults {
					if left != 0 {
						t.Errorf("%s skipped %d failures", phase, left)
					}
				}
				if r["outcome"] != tc.outcome || r.stringValue("failure") != tc.failure || !strings.Contains(r.stringValue("message"), tc.reason) {
					t.Errorf("got %v, %v, %q", r["outcome"], r["failure"], r["message"])
				}
				if tc.failure != "" && !strings.Contains(r.stringValue("message"), "failed 3 times") {
					t.Error(r["message"])
				}
				switch tc.outcome {
				case "rolled_back":
					f.check(t, "running", "old")
					f.check(t, "layers/new", "")
					f.check(t, "layers/old", "present")
					if tc.name == "verification" {
						next := f.run(t, workerOrder("next", "v3"), "succeeded")
						if next["previous_image_id"] != "old" {
							t.Fatal(next)
						}
					}
				case "succeeded":
					f.check(t, "running", "new")
				}
				if tc.failure == "rollback_failed" {
					if !strings.Contains(r.stringValue("message"), "inspection failed in verifying") || !strings.Contains(r.stringValue("message"), "inspection failed in rolling_back") {
						t.Errorf("lost failure history: %v", r["message"])
					}
					if strings.Contains(f.read(t, "trace"), "rmi ") {
						t.Fatal("removed an image during failed recovery")
					}
					f.check(t, "layers/new", "present")
					f.check(t, "layers/old", "present")
				}
			})
		})
	}
}

func TestDaemonFailedFinalSaveBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWorkerFixture(t)
		c := workerOrder("blocked", "v2")
		c.Record["phase"], c.Record["attempts"] = "verifying", 2
		if err := c.save(); err != nil {
			t.Fatal(err)
		}

		// Make further writes fail after recordError reads the last saved phase.
		saved := filepath.Join(stateDirectory(), "saved")
		previous := dockerCommand
		t.Cleanup(func() { dockerCommand = previous })
		dockerCommand = func(args ...string) *exec.Cmd {
			if args[0] == "logs" {
				if err := os.Rename(c.directory, saved); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(c.directory, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			return previous(args...)
		}
		start := time.Now()
		recordError(t.Context(), c, f.engine, errors.New("worker unavailable"))
		if time.Since(start) <= 0 {
			t.Error("failed save would immediately retry the same deployment")
		}
		if r, err := loadRecord(saved, "blocked"); err != nil || r["phase"] != "verifying" || r["attempts"] != float64(2) {
			t.Fatal(r, err)
		}
	})
}
