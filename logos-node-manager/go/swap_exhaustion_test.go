package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

// An interrupted swap may have stopped before or after Compose. Exhausting
// observation retries cannot tell us which container is serving requests.
func TestWorkerExhaustedDrainRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, running string
		inspections   int
		missingBundle bool
	}{
		{"old worker", "", 3, false},
		{"other worker", "v3", 3, false},
		{"inspection still unavailable", "", 4, false},
		{"inspection retries exhausted", "", 6, false},
		{"already replaced", "v2", 3, false},
		{"missing release before swap", "", 0, true},
		{"missing release after swap", "v2", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Setenv("CONFIG_HASH", "")
				t.Setenv("RUNNING", "true")
				t.Setenv("FAIL_SWAP", "no")
				t.Setenv("NODE_MANAGER_RECONNECT_TIMEOUT_S", ".02")
				checks, releases := 0, 0
				c := maintenanceNode(t, drainRuntime, func(call string) (int, string) {
					switch call {
					case "cordon":
						return 200, `{"status":"granted","drained":true,"session_id":"old"}`
					case "status":
						checks++
						return 200, `{"status":"no_lease","online":true,"first_status_received":true,"session_id":"old"}`
					case "release":
						releases++
						return 200, `{"status":"no_lease"}`
					default:
						t.Fatalf("unexpected call %s", call)
						return 500, ""
					}
				})
				f := workerFixture{os.Getenv("NODE_MANAGER_PROJECT_DIR"), configuredEngine(false)}
				c.Record["phase"], c.Record["from_logos"] = "queued", true
				for range 3 {
					if err := f.engine.deployPhase(t.Context(), c); err != nil {
						t.Fatal(err)
					}
				}
				if c.Record["phase"] != "swapping" || c.Record["cordoned_at"] == nil {
					t.Fatal(c.Record)
				}
				if tc.running != "" {
					f.put(t, "current", tc.running)
				}
				f.put(t, "previous.yml", "previous")
				prior := filepath.Join(f.root, "previous.yml")
				c.Record["previous_compose_file"] = prior
				if tc.missingBundle {
					c.Record["compose_file"] = filepath.Join(f.root, "missing.yml")
				}
				if err := c.save(); err != nil {
					t.Fatal(err)
				}
				failures := tc.inspections
				deploymentCommand(t, func(args []string) *exec.Cmd {
					if args[0] == "inspect" && failures > 0 {
						failures--
						return deploymentFailure("inspection unavailable")
					}
					return nil
				})
				got := runUntilFinished(t, f, c)
				trace := f.read(t, "trace")
				swaps := strings.Count(trace, " up ")
				if failures != 0 || checks != min(tc.inspections, 3) || releases != 1 || got["cordon_released_at"] == nil {
					t.Fatalf("checks %d, releases %d, remaining failures %d", checks, releases, failures)
				}
				if tc.running == "v2" {
					if got["outcome"] != "rolled_back" || swaps != 1 || !strings.Contains(trace, prior) {
						t.Fatalf("replacement not restored with previous bundle: %v/%v, swaps %d", got["outcome"], got["failure"], swaps)
					}
					f.check(t, "current", "v1")
					return
				}
				failure := "drain_unknown"
				if tc.inspections == 6 {
					failure = "rollback_failed"
				}
				if swaps != 0 || got["outcome"] != "failed" || got["failure"] != failure || strings.Contains(trace, "logs ") {
					t.Fatalf("live worker at risk: %v/%v, swaps %d", got["outcome"], got["failure"], swaps)
				}
				f.check(t, "current", tc.running)
			})
		})
	}
}
