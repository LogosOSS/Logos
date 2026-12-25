package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

// This is a local executable installed by fakeDocker. A successful up changes only
// a file in the test's private directory, after confirming the old session is durable.
const drainRuntime = `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$1" in
  inspect)
    tag=v1
    id=initial
    if test -f current; then tag=$(cat current); RUNNING=true; id=replaced; fi
    printf '[{"Id":"container-%s","Image":"%s","Config":{"Image":"repo:%s","Labels":{"com.docker.compose.config-hash":"one"}},"State":{"Running":%s}}]' "$id" "$tag" "$tag" "$RUNNING"
    ;;
  image) case "$*" in *repo:v2) echo v2 ;; *) echo v1 ;; esac ;;
  logs|tag) ;;
  compose)
    case "$*" in
      *' pull '*) ;;
      *'config --hash'*) echo "$CONFIG_HASH" ;;
      *'config --images'*) echo "repo:$IMAGE_TAG" ;;
      *' up '*)
        grep -q '"session_before": "old"' state/deployments/order.json || exit 3
        if test "$FAIL_SWAP" = yes; then exit 2; fi
        echo "$IMAGE_TAG" > current
        ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac`

func runWorkerReplacement(t *testing.T, c change) Record {
	t.Helper()
	c.Record["phase"] = "queued"
	e := configuredEngine(false)
	for range 6 {
		if c.Record["phase"] == "done" {
			break
		}
		if err := e.deployPhase(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	return savedDrain(t, c)
}

func TestWorkerCordonFollowsReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, failure, expected string
		swaps                            int
	}{
		{"success", "succeeded", "", "v2", 1},
		{"reconnect timeout", "rolled_back", "verify_failed", "v1", 2},
		{"swap failure", "failed", "swap_failed", "v1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Setenv("CONFIG_HASH", "")
				t.Setenv("RUNNING", "true")
				t.Setenv("FAIL_SWAP", "no")
				if tc.name == "swap failure" {
					t.Setenv("FAIL_SWAP", "yes")
				}
				t.Setenv("NODE_MANAGER_RECONNECT_TIMEOUT_S", "30")
				cordons, statuses, releases := 0, 0, 0
				c := maintenanceNode(t, drainRuntime, func(call string) (int, string) {
					switch call {
					case "cordon":
						cordons++
						if tc.name != "success" && cordons <= 3 {
							return 200, `{"status":"granted","in_flight":{"worker":2}}`
						}
						return 200, `{"status":"granted","drained":true,"session_id":"old"}`
					case "status":
						statuses++
						if tc.failure == "verify_failed" {
							return 200, `{"online":false,"first_status_received":false,"session_id":null}`
						}
						if statuses == 1 {
							return 200, `{"online":true,"first_status_received":true,"session_id":"old"}`
						}
						if statuses == 2 {
							return 200, `{"online":true,"first_status_received":false,"session_id":"new"}`
						}
						return 200, `{"online":true,"first_status_received":true,"session_id":"new"}`
					case "release":
						releases++
						trace, err := os.ReadFile(os.Getenv("TRACE"))
						if err != nil || strings.Count(string(trace), " up ") != tc.swaps {
							t.Fatal("released at wrong time", string(trace), err)
						}
						return 200, "{}"
					default:
						t.Fatalf("unexpected call %s", call)
						return 500, ""
					}
				})
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				r := runWorkerReplacement(t, c)
				if releases != 1 || r["cordon_released_at"] == nil || r["outcome"] != tc.outcome || r.stringValue("failure") != tc.failure {
					t.Fatal(r, cordons, releases)
				}
				if tc.name == "success" {
					var phases []string
					for _, event := range snapshot(r)["events"].([]map[string]string) {
						phases = append(phases, event["phase"])
					}
					if statuses != 3 || cordons != 1 || !slices.Equal(phases, []string{"pulling", "draining", "draining", "draining", "swapping", "verifying", "verifying", "done"}) {
						t.Fatal("wrong polling or phase sequence", statuses, cordons, phases)
					}
				} else if cordons != 4 {
					t.Fatal("did not wait for the drain", cordons)
				}
				if tc.failure == "verify_failed" && (!strings.Contains(r.stringValue("message"), "within 30 s") || statuses != 7) {
					t.Fatal(r["message"], statuses)
				}
				current, err := inspectOne(t.Context(), configuredEngine(false).container)
				if err != nil || current == nil || current.Image != tc.expected {
					t.Fatal("unexpected final container", current, err)
				}
			})
		})
	}
}

func TestDrainAvoidsUnnecessaryReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, hash, running string
		calls               int
	}{
		{"same", "worker one", "true", 0},
		{"changed", "worker two", "true", 1},
		{"unknown", "", "true", 1},
		{"stopped", "worker one", "false", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_SERVICE", "worker")
			t.Setenv("CONFIG_HASH", tc.hash)
			t.Setenv("RUNNING", tc.running)
			t.Setenv("FAIL_SWAP", "no")
			calls := 0
			c := maintenanceNode(t, drainRuntime, func(call string) (int, string) {
				switch call {
				case "cordon":
					calls++
					return 200, `{"status":"granted","drained":true,"session_id":"old"}`
				case "status":
					return 200, `{"online":true,"session_id":"new","first_status_received":true}`
				case "release":
					return 200, "{}"
				default:
					t.Fatalf("unexpected call %s", call)
					return 500, ""
				}
			})
			c.Record["tag"] = "v1"
			r := runWorkerReplacement(t, c)
			trace, err := os.ReadFile(os.Getenv("TRACE"))
			if err != nil || calls != tc.calls || strings.Count(string(trace), " up ") != tc.calls {
				t.Fatal(err, calls, string(trace))
			}
			if calls == 0 && r["outcome"] != "unchanged" || calls == 1 && r["outcome"] != "succeeded" {
				t.Fatal(r)
			}
		})
	}
}

func TestDrainRetryWindowDependsOnHavingACordon(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		granted                 bool
		code, errors, wantCalls int
		fail                    bool
	}{
		{"temporary", false, 503, 2, 3, false},
		{"no response", false, 503, 10, 5, false},
		{"permanent", false, 403, 1, 1, false},
		{"temporary after grant", true, 503, 40, 42, false},
		{"failure after grant", true, 403, 1, 2, true},
		{"timeout after grant", true, 503, 100, 46, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, releases := 0, 0
				c := maintenanceFixture(t, func(call string) (int, string) {
					if call == "release" {
						releases++
						return 200, "{}"
					}
					calls++
					if call != "cordon" || calls > tc.wantCalls {
						t.Fatalf("unexpected %s after %d calls", call, calls)
					}
					if tc.granted && calls == 1 {
						return 200, `{"status":"granted","drained":false}`
					}
					if tc.errors > 0 {
						tc.errors--
						return tc.code, `{"detail":"unavailable"}`
					}
					return 200, `{"status":"granted","drained":true,"session_id":"old"}`
				})
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				t.Setenv("NODE_MANAGER_ORCHESTRATOR_RETRY_WINDOW_S", "20")
				t.Setenv("NODE_MANAGER_DRAIN_TIMEOUT_S", "225")
				if err := configuredEngine(false).drain(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				r := savedDrain(t, c)
				if tc.fail {
					if r["failure"] != "drain_unknown" || !strings.Contains(r.stringValue("message"), "may still have requests running") || releases != 1 {
						t.Fatal(r)
					}
				} else if r["phase"] != "swapping" || releases != 0 {
					t.Fatal(r)
				}
				if calls != tc.wantCalls {
					t.Fatal("unexpected attempts", calls)
				}
				if r["cordoned_at"] == nil {
					if err := verifyReconnect(t.Context(), c); err != nil {
						t.Fatal(err)
					}
				}
				data, _ := json.Marshal(r)
				if strings.Contains(string(data), "fixture-key") {
					t.Fatal("stored the maintenance key")
				}
			})
		})
	}
}

func TestInterruptedDrainKeepsItsGrantAcrossRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	c := maintenanceFixture(t, func(call string) (int, string) {
		if call != "cordon" {
			t.Fatal("unexpected release")
		}
		calls++
		switch calls {
		case 1:
			return 200, `{"status":"granted"}`
		case 2:
			cancel()
		}
		return 200, `{"status":"granted","drained":true}`
	})
	e := configuredEngine(false)
	if err := e.drain(ctx, c); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	old := savedDrain(t, c)
	if old["phase"] != "draining" || old["cordoned_at"] == nil || old["cordon_released_at"] != nil {
		t.Fatal(old)
	}
	before := old["cordoned_at"]
	if err := e.drain(t.Context(), change{c.directory, old}); err != nil {
		t.Fatal(err)
	}
	r := savedDrain(t, c)
	if calls != 3 || r["phase"] != "swapping" || r["cordoned_at"] != before {
		t.Fatal(r)
	}
}

func TestDrainDoesNotRepeatUnchangedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := 0
		c := maintenanceFixture(t, func(call string) (int, string) {
			n++
			return 200, fmt.Sprintf(`{"status":"granted","drained":%t,"in_flight":{"worker":3}}`, n == 101)
		})
		t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
		if err := configuredEngine(false).drain(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		r := savedDrain(t, c)
		if n != 101 || r["drained_requests"] != 3.0 || !slices.Equal(drainNotes(r), []string{
			"cordoned the node at the orchestrator",
			"waiting for 3 active requests (0 tracked by the orchestrator, 3 on the worker)",
			"the node has drained after 500 s",
		}) {
			t.Fatal(r)
		}
	})
}

func TestRevokedCordonRequiresAnotherGrant(t *testing.T) {
	for _, tc := range []string{"forbidden", "unexpected", "timeout", "reacquired", "disabled", "missing key"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c := maintenanceFixture(t, func(call string) (int, string) {
					if call != "cordon" {
						t.Fatal("unexpected maintenance action", call)
					}
					calls++
					switch calls {
					case 1:
						return 200, `{"status":"granted","drained":false,"in_flight":{"worker":0}}`
					case 2:
						return 200, `{"status":"denied","reason":"lease_revoked"}`
					case 3:
						cancel()
						return 403, "{}"
					}
					switch tc {
					case "unexpected":
						return 200, `{"status":"unknown"}`
					case "timeout":
						if calls > 8 {
							t.Fatal("wait for another grant did not end")
						}
						return 503, "{}"
					case "reacquired":
						if calls == 4 {
							return 503, "{}"
						}
						return 200, `{"status":"granted","drained":true,"session_id":"new","in_flight":{"worker":2}}`
					default:
						return 403, "{}"
					}
				})
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				t.Setenv("NODE_MANAGER_DRAIN_TIMEOUT_S", "15")
				t.Setenv("NODE_MANAGER_ORCHESTRATOR_RETRY_WINDOW_S", "1")
				e := configuredEngine(false)
				if err := e.drain(ctx, c); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				r := savedDrain(t, c)
				if r["phase"] != "draining" || r["cordoned_at"] != nil || r["drained_requests"] != 0.0 {
					t.Fatal(r)
				}
				switch tc {
				case "disabled":
					t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "false")
				case "missing key":
					t.Setenv("NODE_MANAGER_NODE_KEY", "")
				}
				if err := e.drain(t.Context(), change{c.directory, r}); err != nil {
					t.Fatal(err)
				}
				r = savedDrain(t, c)
				if tc == "reacquired" {
					if r["phase"] != "swapping" || r["session_before"] != "new" || r["drained_requests"] != 2.0 {
						t.Fatal(r)
					}
				} else if r["phase"] != "done" || r["failure"] != "drain_unknown" || r["cordon_released_at"] != nil {
					t.Fatalf("phase=%v failure=%v attempts=%d", r["phase"], r["failure"], calls)
				}
			})
		})
	}
}
