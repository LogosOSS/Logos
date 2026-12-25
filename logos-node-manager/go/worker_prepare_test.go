package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const lastWorkerBundle = "state/compose/.current/worker.yml"
const classicMissing = "manifest for registry.example/logos/logos-node-manager:v2 not found: manifest unknown"

func TestWorkerComposeCheckedBeforePullAndKept(t *testing.T) {
	f := newWorkerFixture(t)
	f.bundled(t, true)
	r := f.run(t, workerOrder("release", "v2"), "succeeded")
	path := filepath.Join(stateDirectory(), "compose", "release", "worker.yml")
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("release\n")))
	if r["compose_file"] != path || r["compose_sha256"] != hash || r["compose_settled"] != true {
		t.Fatal(r)
	}
	if !strings.Contains(releaseNotes(r), "using the compose file worker.yml of tag v2 (sha256 "+hash[:12]+")") {
		t.Fatal(releaseNotes(r))
	}
	f.check(t, lastWorkerBundle, "release")
	f.check(t, "started", "release")
	trace := f.read(t, "trace")
	check, pull := strings.Index(trace, " config -q|"), strings.Index(trace, " pull worker|")
	if check < 0 || pull <= check {
		t.Fatal(trace)
	}
	for _, line := range strings.Split(trace, "\n") {
		if strings.HasPrefix(line, "compose ") && !strings.Contains(line, " -f "+path+" ") {
			t.Fatal(line)
		}
	}
}

func TestWorkerComposeUsesHostOnlyForAbsentBundleOrExplicitOptOut(t *testing.T) {
	for _, tc := range []struct{ name, problem string }{
		{"disabled", ""},
		{"classic", classicMissing},
		{"containerd", `failed to resolve reference "registry.example/logos/logos-node-manager:v2": registry.example/logos/logos-node-manager:v2: not found`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerFixture(t)
			enabled := tc.problem != ""
			f.bundled(t, enabled)
			t.Setenv("BUNDLE_ERROR", tc.problem)
			r := f.run(t, workerOrder("release", "v2"), "succeeded")
			if r["compose_file"] != "" || r["compose_settled"] != true || fileExists(filepath.Join(f.root, lastWorkerBundle)) {
				t.Fatal(r)
			}
			if strings.Contains(f.read(t, "trace"), "pull registry.example/") != enabled {
				t.Fatal("unexpected manager pull")
			}
			if strings.Contains(releaseNotes(r), "carries no compose file: using the compose file of the host") != enabled {
				t.Fatal(releaseNotes(r))
			}
			f.check(t, "started", "host")
		})
	}
}

func TestWorkerComposeFailurePrecedesWorkerPull(t *testing.T) {
	for _, tc := range []struct{ variable, problem, reason string }{
		{"BUNDLE_ERROR", "unauthorized: authentication required", "could not be downloaded"},
		{"INVALID", "required variable MISSING_OPTION is missing a value", "does not work with the .env file of this host"},
	} {
		t.Run(tc.variable, func(t *testing.T) {
			f := newWorkerFixture(t)
			f.bundled(t, true)
			t.Setenv(tc.variable, tc.problem)
			r := f.run(t, workerOrder("release", "v2"), "failed")
			message := r.stringValue("message")
			if r["failure"] != "pull_failed" || r["compose_file"] != "" ||
				!strings.Contains(message, tc.reason) || !strings.Contains(message, tc.problem) ||
				!strings.HasSuffix(message, "Nothing on the host was touched.") {
				t.Errorf("%v: %s", r["failure"], message)
			}
			if notes := releaseNotes(r); strings.Contains(notes, "using the compose file worker.yml") {
				t.Error("unvalidated file was reported as selected", notes)
			}
			trace := f.read(t, "trace")
			if strings.Contains(trace, " pull worker") || strings.Contains(trace, " up ") {
				t.Fatal(trace)
			}
			f.check(t, "running", "old")
			f.check(t, "tags/latest", "old")
		})
	}
}

func TestWorkerRestartUsesRecordedCompose(t *testing.T) {
	for _, mode := range []string{"saved", "missing", "directory"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkerFixture(t)
			f.bundled(t, true)
			c := workerOrder("resumed", "v2")
			path := "state/compose/resumed/worker.yml"
			c.Record["phase"] = "swapping"
			c.Record["compose_settled"] = true
			c.Record["compose_file"] = filepath.Join(f.root, path)
			if mode == "saved" {
				f.put(t, path, "saved\n")
				c.Record["phase"] = "pulling"
			} else if mode == "directory" {
				f.put(t, path+"/not-a-file", "")
			}
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			r, err := loadRecord(c.directory, "resumed")
			if err != nil {
				t.Fatal(err)
			}
			c.Record = r
			if mode == "saved" {
				f.run(t, c, "succeeded")
				f.check(t, "started", "saved")
			} else if err := f.engine.deploy(t.Context(), c); err == nil || !strings.Contains(err.Error(), "compose file of this deployment is missing") {
				t.Errorf("expected missing file error, got %v", err)
			}
			trace := f.read(t, "trace")
			if strings.Contains(trace, "pull registry.example/") || (mode != "saved" && trace != "") {
				t.Fatal(trace)
			}
		})
	}
}

func TestWorkerRollbackKeepsLastSuccessfulCompose(t *testing.T) {
	for _, mode := range []string{"new bundle", "disabled", "missing bundle"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkerFixture(t)
			f.bundled(t, true)
			f.put(t, "bundle", "previous\n")
			t.Setenv("RELEASE", "old")
			f.run(t, workerOrder("first", "latest"), "unchanged")
			f.check(t, lastWorkerBundle, "previous")
			f.put(t, "bundle", "rejected\n")
			t.Setenv("RELEASE", "new")
			t.Setenv("REJECT", "true")
			attempted := "host"
			switch mode {
			case "new bundle":
				attempted = "rejected"
			case "disabled":
				f.bundled(t, false)
			case "missing bundle":
				t.Setenv("BUNDLE_ERROR", classicMissing)
			}
			r := f.run(t, workerOrder("second", "v2"), "rolled_back")
			if mode == "new bundle" {
				b, err := os.ReadFile(r.stringValue("compose_file"))
				if err != nil || string(b) != "rejected\n" {
					t.Fatal(string(b), err)
				}
			} else if r.stringValue("compose_file") != "" {
				t.Fatal(r)
			}
			f.check(t, "started", "previous\n"+attempted+"\nprevious")
			f.check(t, lastWorkerBundle, "previous")
			f.check(t, "running", "old")
			if !strings.Contains(f.read(t, "trace"), " --force-recreate --pull never worker|latest") {
				t.Fatal("previous image not restored offline")
			}
		})
	}
}

func TestWorkerRejectsInvalidBundleBeforeSelection(t *testing.T) {
	f := newWorkerFixture(t)
	f.bundled(t, true)
	t.Setenv("INVALID", "missing required variable")
	c := workerOrder("release", "v2")
	if err := f.engine.prepare(t.Context(), c); err == nil || f.engine.activeFile != "" || c.Record["compose_settled"] != false {
		t.Fatal("invalid compose selected", f.engine.activeFile, c, err)
	}
}
