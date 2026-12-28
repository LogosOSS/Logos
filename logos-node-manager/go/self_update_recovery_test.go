package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// All container and image state is synthetic. A marker models the backup pin,
// which must be released before the engine accepts removal of the held image.
const recoveredManagerCommands = `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$*" in
 'inspect --type container nm-self-update')
  case "$HELPER" in
   offline) echo 'engine unavailable' >&2; exit 1 ;;
   gone) echo 'No such container' >&2; exit 1 ;;
   running) echo '[{"State":{"Running":true}}]' ;;
   stopped) echo '[{"State":{"Running":false,"ExitCode":137}}]' ;;
   *) exit 2 ;;
  esac ;;
 'inspect --type container '*)
   if test "$MANAGER" = unavailable; then echo 'engine unavailable' >&2; exit 1; fi
   printf '[{"Image":"%s","Config":{"Labels":{"com.docker.compose.project.config_files":"%s"}}}]\n' "$MANAGER" "$CONFIG_PATHS" ;;
 'logs --tail 10 nm-self-update') echo "$LAST_LOG" ;;
 'create '*)
   if test "$PIN" = full; then echo 'no space left on device' >&2; exit 1; fi
   : > pin ;;
 'rm -f nm-self-update-kept-upgrade') : > released ;;
 'rm -f nm-self-update') if test "$BLOCK_REMOVAL" = yes; then exit 1; fi; : > removed ;;
 'image inspect '*'repo:previous') echo "$PREVIOUS" ;;
 'image inspect '*'old')
   if test -f deleted; then echo 'No such image' >&2; exit 1; fi
   echo old ;;
 'rmi old')
   if test -f pin && ! test -f released; then exit 1; fi
   : > deleted ;;
 'rmi '*) ;;
 *) exit 2 ;;
esac`

func recoveryFixture(t *testing.T, helper, manager string) workerFixture {
	t.Helper()
	f := selfFixture(t, recoveredManagerCommands)
	t.Setenv("HELPER", helper)
	t.Setenv("MANAGER", manager)
	t.Setenv("CONFIG_PATHS", "")
	t.Setenv("LAST_LOG", "Killed")
	t.Setenv("PREVIOUS", "old")
	t.Setenv("PIN", "ok")
	t.Setenv("BLOCK_REMOVAL", "no")
	return f
}

func TestSelfUpdateHelperDeadline(t *testing.T) {
	for _, state := range []string{"running", "offline"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := recoveryFixture(t, state, "old")
				c := selfRecord("upgrade", "verifying")
				saveUpdate(t, c)
				time.Sleep(time.Hour - time.Second)
				for _, pending := range []bool{false, true} {
					if busy, err := processSelfUpdates(t.Context(), pending); err != nil || !busy || storedUpdate(t, c)["phase"] != "verifying" {
						t.Fatal("helper lost ownership", err)
					}
				}
				time.Sleep(2 * time.Second)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				watchHelper(ctx, f.engine, c)
				if storedUpdate(t, c)["phase"] != "verifying" {
					t.Error("cancellation overwrote an active helper")
				}
				if busy, err := processSelfUpdates(t.Context(), true); err != nil || busy {
					t.Fatal("timeout did not release queue", err)
				}
				assertRecord(t, c.directory, "upgrade", "failed", "timed_out")
				removed := fileExists(filepath.Join(f.root, "removed"))
				note := storedUpdate(t, c).stringValue("message")
				if removed != (state == "running") || strings.Contains(note, "was removed") != removed {
					t.Fatal("helper removal or diagnostic mismatch", note)
				}
			})
		})
	}
}

func TestSelfUpdateAdoptHelperResult(t *testing.T) {
	for _, tc := range []struct {
		phase, image, outcome, failure, reason string
		keep                                   bool
	}{
		{"verifying", "new", "succeeded", "", "now running", true},
		{"swapping", "new", "succeeded", "", "now running", true},
		{"rolling_back", "new", "failed", "rollback_failed", "rollback did not finish", false},
		{"rolling_back", "old", "rolled_back", "verify_failed", "runs again", false},
		{"handed_over", "old", "failed", "helper_failed", "still runs", false},
		{"verifying", "unrelated", "failed", "internal_error", "neither the old nor the new", false},
		{"verifying", "unavailable", "failed", "internal_error", "could not be read afterwards", false},
	} {
		t.Run(tc.phase+"_"+tc.image, func(t *testing.T) {
			f := recoveryFixture(t, "stopped", tc.image)
			c := selfRecord("upgrade", tc.phase)
			saveUpdate(t, c)
			if busy, err := processSelfUpdates(t.Context(), false); err != nil || busy {
				t.Fatal("adoption", err)
			}
			assertRecord(t, c.directory, "upgrade", tc.outcome, tc.failure)
			r := storedUpdate(t, c)
			note := r.stringValue("message")
			if !strings.Contains(note, "exit code 137: Killed") || !strings.Contains(note, tc.reason) {
				t.Error("lost recovery context", note)
			}
			if !fileExists(filepath.Join(f.root, "removed")) || r["previous_kept"] != tc.keep || fileExists(filepath.Join(f.root, "pin")) != tc.keep {
				t.Fatal("wrong helper or pin state")
			}
			if tc.keep {
				if _, err := processSelfUpdates(t.Context(), false); err != nil {
					t.Fatal(err)
				}
				trace := f.read(t, "trace")
				if storedUpdate(t, c)["cleaned_up"] != true ||
					strings.Contains(trace, "rmi ") ||
					!strings.Contains(trace, "io.logos.self-update-kept=upgrade old") {
					t.Error("lost unverified backup")
				}
			}
		})
	}
}

func TestSelfUpdateMissingOrUnpinnedHelper(t *testing.T) {
	f := recoveryFixture(t, "gone", "old")
	c := selfRecord("upgrade", "handed_over")
	saveUpdate(t, c)
	if _, err := watchHelper(t.Context(), f.engine, c); err != nil {
		t.Fatal(err)
	}
	if r := storedUpdate(t, c); r["failure"] != "helper_failed" || !strings.Contains(r.stringValue("message"), "helper container is gone") {
		t.Error("missing helper reason")
	}
	t.Setenv("MANAGER", "new")
	t.Setenv("HELPER", "stopped")
	t.Setenv("LAST_LOG", "prefix"+strings.Repeat("ü", 500))
	t.Setenv("PIN", "full")
	c = selfRecord("other", "verifying")
	saveUpdate(t, c)
	if _, err := watchHelper(t.Context(), f.engine, c); err != nil {
		t.Fatal(err)
	}
	r := storedUpdate(t, c)
	note := r.stringValue("message")
	if r["outcome"] != "succeeded" ||
		r["previous_kept"] != true ||
		!strings.Contains(note, "image prune can remove it") ||
		!strings.Contains(note, "no space left on device") {
		t.Error("missing pin warning")
	}
	if strings.Contains(note, "prefix") || !strings.Contains(note, strings.Repeat("ü", 500)) {
		t.Error("wrong log tail")
	}
}

func TestSelfUpdateKeepsLastHelperWrite(t *testing.T) {
	f := recoveryFixture(t, "stopped", "unavailable")
	stale := selfRecord("upgrade", "verifying")
	finished := selfRecord("upgrade", "done")
	finished.Record["outcome"], finished.Record["message"] = "succeeded", "final result"
	saveUpdate(t, finished)
	if busy, err := watchHelper(t.Context(), f.engine, stale); err != nil || busy {
		t.Fatal(err)
	}
	if storedUpdate(t, stale)["message"] != "final result" || !fileExists(filepath.Join(f.root, "removed")) {
		t.Fatal("overwrote the final helper result")
	}
}

func completedUpdate(id, outcome string, kept, cleaned bool) change {
	c := selfRecord(id, "done")
	c.Record["outcome"], c.Record["previous_kept"], c.Record["cleaned_up"] = outcome, kept, cleaned
	return c
}

func TestSelfUpdateCleanupRequiresStoppedHelper(t *testing.T) {
	for _, state := range []string{"running", "offline", "stopped"} {
		t.Run(state, func(t *testing.T) {
			f := recoveryFixture(t, state, "new")
			c := completedUpdate("upgrade", "succeeded", false, false)
			saveUpdate(t, c)
			busy, err := processSelfUpdates(t.Context(), false)
			if busy || (err != nil) != (state == "offline") {
				t.Fatal("unexpected cleanup state", err)
			}
			trace := f.read(t, "trace")
			if state != "stopped" {
				if storedUpdate(t, c)["cleaned_up"] != false || strings.Count(trace, "|") != 1 {
					t.Fatal("cleanup before helper exit")
				}
				return
			}
			if storedUpdate(t, c)["cleaned_up"] != true ||
				!fileExists(filepath.Join(f.root, "removed")) ||
				!strings.Contains(trace, "rmi repo:previous") ||
				!strings.Contains(trace, "rmi old|") {
				t.Fatal("incomplete cleanup")
			}
			if _, err := processSelfUpdates(t.Context(), false); err != nil || trace != f.read(t, "trace") {
				t.Fatal("repeated cleanup")
			}
		})
	}
}

func TestSelfUpdateReleasesOnlyOlderVerifiedBackups(t *testing.T) {
	for _, tc := range []struct {
		name, outcome                                            string
		olderKept, newerKept, removeOld, removeNew, removeTarget bool
	}{
		{"verified", "succeeded", true, false, true, true, false},
		{"failed", "failed", true, false, false, false, false},
		{"unchanged", "unchanged", true, false, false, false, false},
		{"rolled back", "rolled_back", true, false, false, false, true},
		{"unverified", "succeeded", true, true, false, false, false},
		{"newer backup", "succeeded", false, true, true, false, false},
		{"newer failed rollback", "failed", false, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := recoveryFixture(t, "gone", "latest")
			t.Setenv("PREVIOUS", "new")
			older := completedUpdate("upgrade", "succeeded", tc.olderKept, tc.olderKept)
			older.Record["requested_at"] = "2000-01-01T00:00:00Z"
			if tc.olderKept {
				f.put(t, "pin", "")
			}
			newer := completedUpdate("next", tc.outcome, tc.newerKept, false)
			newer.Record["requested_at"] = "2000-01-01T00:00:01Z"
			newer.Record["previous_image_id"], newer.Record["target_image_id"] = "new", "latest"
			if tc.outcome == "failed" {
				newer.Record["failure"] = "rollback_failed"
			}
			saveUpdate(t, older)
			saveUpdate(t, newer)
			if _, err := processSelfUpdates(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			trace := f.read(t, "trace")
			if strings.Contains(trace, "rmi old|") != tc.removeOld ||
				strings.Contains(trace, "rmi new|") != tc.removeNew ||
				strings.Contains(trace, "rmi latest|") != tc.removeTarget ||
				strings.Contains(trace, "rmi repo:previous|") != tc.removeNew {
				t.Fatal("removed wrong image", trace)
			}
			a, b := storedUpdate(t, older), storedUpdate(t, newer)
			if a["cleaned_up"] != true ||
				b["cleaned_up"] != true ||
				a["previous_kept"] != (tc.olderKept && !tc.removeOld) ||
				b["previous_kept"] != tc.newerKept {
				t.Error("lost pin or skipped cleanup")
			}
		})
	}
}

func TestSelfUpdatePruning(t *testing.T) {
	for _, mode := range []string{"plain", "pending", "kept", "in use", "cleanup", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			f := recoveryFixture(t, "gone", "new")
			dir := filepath.Join(stateDirectory(), "self-update")
			for i := range 12 {
				id := fmt.Sprintf("update-%02d", i)
				c := completedUpdate(id, "failed", mode == "kept" && i == 0, mode == "plain" || mode == "kept" || mode == "in use")
				c.Record["requested_at"] = "2000-01-01T00:00:00Z"
				saveUpdate(t, c)
				f.put(t, "state/compose/self-"+id+"/worker.yml", "services: {}")
			}
			running := filepath.Join(stateDirectory(), "compose", "self-update-00", "worker.yml")
			switch mode {
			case "cleanup", "unreadable":
				t.Setenv("CONFIG_PATHS", running)
				if mode == "unreadable" {
					t.Setenv("MANAGER", "unavailable")
				}
				if _, err := processSelfUpdates(t.Context(), false); (err != nil) != (mode == "unreadable") {
					t.Fatal(err)
				}
			default:
				records, err := listRecords(dir)
				if err != nil {
					t.Fatal(err)
				}
				var used []string
				if mode == "in use" {
					used = []string{running}
				}
				pruneRecords(dir, records, 10, used)
			}
			for i := range 12 {
				id := fmt.Sprintf("update-%02d", i)
				want := i >= 2 || mode == "pending" || mode == "unreadable" || i == 0 && mode != "plain"
				r, err := loadRecord(dir, id)
				if err != nil || (r != nil) != want || fileExists(filepath.Join(stateDirectory(), "compose", "self-"+id, "worker.yml")) != want {
					t.Fatal("wrong pruning", id, err)
				}
				if want && mode == "unreadable" && r["cleaned_up"] != true {
					t.Fatal("cleanup not persisted")
				}
			}
		})
	}
}

func TestSelfUpdateReleaseAfterUnknownBackup(t *testing.T) {
	f := recoveryFixture(t, "gone", "latest")
	older := completedUpdate("upgrade", "succeeded", true, true)
	older.Record["previous_image_id"] = nil
	older.Record["requested_at"] = "2000-01-01T00:00:00Z"
	saveUpdate(t, older)
	newer := completedUpdate("next", "succeeded", false, false)
	newer.Record["previous_image_id"], newer.Record["target_image_id"] = "new", "latest"
	saveUpdate(t, newer)
	if _, err := processSelfUpdates(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if storedUpdate(t, older)["previous_kept"] != false || !strings.Contains(f.read(t, "trace"), "rm -f nm-self-update-kept-upgrade") {
		t.Fatal("retained a backup with no image ID")
	}
}

func TestSelfUpdateTimeoutRespectsFinalWrite(t *testing.T) {
	f := recoveryFixture(t, "running", "new")
	stale := selfRecord("upgrade", "verifying")
	stale.Record["handed_over_at"] = time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	final := completedUpdate("upgrade", "succeeded", false, false)
	saveUpdate(t, final)
	if busy, err := watchHelper(t.Context(), f.engine, stale); err != nil || busy {
		t.Fatal(err)
	}
	if storedUpdate(t, final)["outcome"] != "succeeded" {
		t.Error("timeout overwrote the helper's final write")
	}
}

func TestSelfUpdateRemovalFailureKeepsOwnership(t *testing.T) {
	f := recoveryFixture(t, "running", "old")
	t.Setenv("BLOCK_REMOVAL", "yes")
	c := selfRecord("upgrade", "swapping")
	c.Record["handed_over_at"] = time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
	saveUpdate(t, c)
	if busy, err := watchHelper(t.Context(), f.engine, c); err == nil || !busy || storedUpdate(t, c)["phase"] != "swapping" {
		t.Fatal("released while the helper still owns the swap")
	}
}
