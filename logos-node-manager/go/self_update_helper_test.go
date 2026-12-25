package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The command double observes the durable phase immediately before each replacement.
const managerSwapScript = `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$1" in
 inspect)
  case "$(cat current)" in
   missing) echo 'No such container' >&2; exit 1 ;;
   old) echo '[{"Id":"first","Image":"old","State":{"Running":true}}]' ;;
   new) printf '[{"Id":"second","Image":"new","State":{"Running":true,"Health":{"Status":"%s"}}}]\n' "$HEALTH" ;;
  esac ;;
 image) echo 'No such image' >&2; exit 1 ;;
 tag) ;;
 compose)
  case "$*" in
   *'config --images'*) echo repo:latest ;;
   *' up -d --no-deps --force-recreate --pull never '*)
      grep -q '"phase": "rolling_back"' state/self-update/upgrade.json
      if test "$MODE" = rollback; then echo 'rollback error' >&2; exit 1; fi
      echo old > current ;;
   *' up -d --no-deps --pull never '*)
      grep -q '"phase": "swapping"' state/self-update/upgrade.json
      case "$MODE" in
        unchanged) ;;
        removed) echo missing > current; exit 1 ;;
        refused) echo 'compose failed' >&2; exit 1 ;;
        *) echo new > current ;;
      esac ;;
   *) exit 2 ;;
  esac ;;
 *) exit 2 ;;
esac`

func selfFixture(t *testing.T, script string) workerFixture {
	t.Helper()
	resetManagerLayout(t)
	root := fakeDocker(t, script)
	f := workerFixture{root, configuredEngine(true)}
	f.put(t, "docker-compose.yml", "services: {}\n")
	f.put(t, ".env", "")
	return f
}

func selfRecord(id, phase string) change {
	dir := filepath.Join(stateDirectory(), "self-update")
	c := change{dir, newRecord(dir, id, "v2", "test")}
	c.Record["phase"] = phase
	if phase != "queued" {
		c.Record["previous_container_id"] = "first"
		c.Record["previous_image_id"], c.Record["previous_image_ref"] = "old", "repo:latest"
		c.Record["target_image_id"], c.Record["target_image_ref"] = "new", "repo:v2"
		c.Record["handed_over_at"] = utcNow()
	}
	return c
}

func saveUpdate(t *testing.T, c change) {
	t.Helper()
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
}

func storedUpdate(t *testing.T, c change) Record {
	t.Helper()
	r, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil || r == nil {
		t.Fatal("missing update", err)
	}
	return r
}

func TestSelfHelperSwapAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		mode, phase, outcome, failure, text string
		code, swaps, restores               int
	}{
		{"success", "handed_over", "succeeded", "", "now running repo:v2", 0, 1, 0},
		{"refused", "handed_over", "failed", "swap_failed", "The previous manager is still running", 11, 1, 0},
		{"removed", "handed_over", "rolled_back", "swap_failed", "Rolled back to repo:latest", 10, 1, 1},
		{"unhealthy", "handed_over", "rolled_back", "verify_failed", "unhealthy", 10, 1, 1},
		{"rollback", "handed_over", "failed", "rollback_failed", "Both images stay on the host", 11, 1, 3},
		{"unchanged", "handed_over", "failed", "swap_failed", "did not replace", 11, 1, 0},
		{"resume", "swapping", "succeeded", "", "now running repo:v2", 0, 0, 0},
		{"restore", "rolling_back", "rolled_back", "verify_failed", "check failed. Rolled back to", 10, 0, 1},
		{"queued", "queued", "failed", "helper_failed", "not handed over", 11, 0, 0},
		{"missing", "handed_over", "rolled_back", "internal_error", "the helper failed 3 times", 10, 0, 1},
		{"directory", "handed_over", "rolled_back", "internal_error", "the helper failed 3 times", 10, 0, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := selfFixture(t, managerSwapScript)
				f.put(t, "current", "old")
				f.put(t, "new.yml", "services: {}")
				f.put(t, "old.yml", "services: {}")
				t.Setenv("MODE", tc.mode)
				t.Setenv("HEALTH", "healthy")
				c := selfRecord("upgrade", tc.phase)
				c.Record["compose_file"] = filepath.Join(f.root, "new.yml")
				c.Record["rollback_compose_file"] = filepath.Join(f.root, "old.yml")
				switch tc.mode {
				case "resume":
					f.put(t, "current", "new")
				case "restore":
					f.put(t, "current", "new")
					c.Record["failure"], c.Record["message"] = "verify_failed", "check failed"
				case "rollback", "unhealthy":
					t.Setenv("HEALTH", "unhealthy")
				case "unchanged":
					c.Record["target_image_id"] = "old"
				case "missing":
					c.Record["compose_file"] = filepath.Join(f.root, "gone")
				case "directory":
					c.Record["compose_file"] = f.root
				}
				saveUpdate(t, c)
				start := time.Now()
				if code := runSelfUpdate("upgrade"); code != tc.code {
					t.Errorf("status %d, want %d", code, tc.code)
				}
				r := storedUpdate(t, c)
				if r["phase"] != "done" ||
					r["outcome"] != tc.outcome ||
					r.stringValue("failure") != tc.failure ||
					!strings.Contains(r.stringValue("message"), tc.text) {
					t.Errorf("unexpected result %v/%v: %v", r["outcome"], r["failure"], r["message"])
				}
				trace := f.read(t, "trace")
				checkSwapCommands(t, trace, tc.swaps, tc.restores)
				if tc.mode == "success" || tc.mode == "resume" {
					checkSwapEvents(t, r, trace, tc.mode)
				}
				if tc.mode == "missing" || tc.mode == "directory" {
					if time.Since(start) != 10*time.Second || !strings.Contains(r.stringValue("message"), "is missing") {
						t.Error("wrong retry interval or missing reason")
					}
				}
				if tc.mode == "rollback" && time.Since(start) != 15*time.Second {
					t.Error("rollback retry pauses")
				}
				if tc.mode == "queued" && trace != "" {
					t.Error("helper took an unassigned order")
				}
				if tc.mode == "refused" && f.read(t, "current") != "old" {
					t.Error("original container changed")
				}
				if tc.outcome == "rolled_back" && f.read(t, "current") != "old" {
					t.Error("previous image not restored")
				}
			})
		})
	}
}

func checkSwapCommands(t *testing.T, trace string, swaps, restores int) {
	t.Helper()
	if strings.Contains(trace, "rmi ") || strings.Contains(trace, " pull logos-") {
		t.Error("helper pulled or removed an image")
	}
	var forward, rollback int
	for _, line := range strings.Split(trace, "\n") {
		if !strings.Contains(line, " up ") {
			continue
		}
		if !strings.Contains(line, "--pull never") {
			t.Error("unexpected registry access")
		}
		if strings.Contains(line, "--force-recreate") {
			rollback++
			if !strings.Contains(line, "/old.yml ") || !strings.HasSuffix(line, "|latest") {
				t.Error("wrong rollback compose or tag")
			}
		} else {
			forward++
			if !strings.Contains(line, "/new.yml ") || !strings.HasSuffix(line, "|v2") {
				t.Error("wrong forward compose or tag")
			}
		}
	}
	if forward != swaps || rollback != restores || strings.Count(trace, "tag old repo:latest|") != restores {
		t.Errorf("swaps %d, restores %d", forward, rollback)
	}
}

func checkSwapEvents(t *testing.T, r Record, trace, mode string) {
	t.Helper()
	events := snapshot(r)["events"].([]map[string]string)
	var phases []string
	for _, event := range events {
		phases = append(phases, event["phase"])
	}
	if mode == "resume" {
		if len(events) == 0 || events[0]["note"] != "the container was already replaced" {
			t.Fatal("missing recovery event")
		}
	} else if !slices.Equal(phases, []string{"swapping", "verifying", "done"}) || !strings.Contains(trace, "tag old repo:previous|") {
		t.Fatal("missing phase or previous image", phases)
	}
	if r["new_container_id"] != "second" {
		t.Error("wrong manager")
	}
}
