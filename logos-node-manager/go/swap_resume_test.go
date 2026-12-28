package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The manager can stop between saving the drain result and calling Compose.
// By the time the manager restarts, the worker may already serve requests again.
func TestWorkerResumesDrainedSwap(t *testing.T) {
	for _, tc := range []struct {
		name, reply, outcome string
		running              string
		code, checks, swaps  int
	}{
		{"expired", `{"status":"no_lease","online":true,"session_id":"old"}`, "failed", "", 200, 1, 0},
		{"busy", `{"status":"leased","online":true,"first_status_received":true,"drained":false,"session_id":"old","in_flight":{"worker":2}}`, "failed", "", 200, 1, 0},
		{"session changed", `{"status":"leased","online":true,"first_status_received":true,"drained":true,"session_id":"other"}`, "failed", "", 200, 1, 0},
		{"missing session", `{"status":"leased","online":true,"first_status_received":true,"drained":true}`, "failed", "", 200, 1, 0},
		{"stale heartbeat", `{"status":"leased","online":false,"first_status_received":true,"drained":true,"session_id":"old"}`, "failed", "", 200, 1, 0},
		{"no telemetry", `{"status":"leased","online":true,"first_status_received":false,"drained":true,"session_id":"old"}`, "failed", "", 200, 1, 0},
		{"unavailable", `{}`, "failed", "", 403, 1, 0},
		{"still drained", `{"status":"leased","online":true,"first_status_received":true,"drained":true,"session_id":"old"}`, "succeeded", "", 200, 1, 1},
		{"already replaced", `{}`, "succeeded", "v2", 200, 0, 0},
		{"other container", `{}`, "failed", "v3", 200, 0, 0},
		{"changed during check", `{"status":"leased","online":true,"first_status_received":true,"drained":true,"session_id":"old"}`, "failed", "", 200, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONFIG_HASH", "")
			t.Setenv("RUNNING", "true")
			t.Setenv("FAIL_SWAP", "no")
			current := ""
			checks, releases := 0, 0
			c := maintenanceNode(t, drainRuntime, func(call string) (int, string) {
				switch call {
				case "cordon":
					return 200, `{"status":"granted","drained":true,"session_id":"old"}`
				case "status":
					if fileExists(current) {
						return 200, `{"online":true,"session_id":"new","first_status_received":true}`
					}
					checks++
					if tc.name == "changed during check" {
						if err := os.WriteFile(current, []byte("v3"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					return tc.code, tc.reply
				case "release":
					releases++
					return 200, "{}"
				default:
					t.Fatalf("unexpected call %s", call)
					return 500, ""
				}
			})
			current = filepath.Join(os.Getenv("NODE_MANAGER_PROJECT_DIR"), "current")
			c.Record["phase"], c.Record["from_logos"] = "queued", true
			e := configuredEngine(false)
			for _, phase := range []string{"queued", "pulling", "draining"} {
				if c.Record["phase"] != phase {
					t.Fatal(c.Record)
				}
				if err := e.deployPhase(t.Context(), c); err != nil {
					t.Fatal(err)
				}
			}
			if tc.running != "" {
				if err := os.WriteFile(current, []byte(tc.running), 0600); err != nil {
					t.Fatal(err)
				}
			}
			r := savedDrain(t, c)
			if r["phase"] != "swapping" || r["cordoned_at"] == nil {
				t.Fatal(r)
			}
			if err := configuredEngine(false).deploy(t.Context(), change{c.directory, r}); err != nil {
				t.Fatal(err)
			}
			r = savedDrain(t, c)
			trace, err := os.ReadFile(os.Getenv("TRACE"))
			if err != nil {
				t.Fatal(err)
			}
			swaps := strings.Count(string(trace), " up ")
			if swaps != tc.swaps || r["outcome"] != tc.outcome || releases != 1 || checks != tc.checks {
				t.Fatalf("rechecks %d, replacements %d, releases %d, outcome %v", checks, swaps, releases, r["outcome"])
			}
			if tc.outcome == "failed" && r["failure"] != "drain_unknown" {
				t.Fatal(r)
			}
		})
	}
}
