package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Keep the production maintenance client and JSON encoding, without opening a socket.
type maintenanceTransport func(*http.Request) (*http.Response, error)

func (f maintenanceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func maintenanceFixture(t *testing.T, answer func(call string) (int, string)) change {
	t.Helper()
	return maintenanceNode(t, "echo 'No such container' >&2; exit 1", answer)
}

func maintenanceNode(t *testing.T, script string, answer func(call string) (int, string)) change {
	t.Helper()
	fakeDocker(t, script)
	t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "true")
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "https://control.invalid/")
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var body Record
		call, ok := strings.CutPrefix(req.URL.Path, "/logosdb/providers/logosnode/node-maintenance/")
		if !ok || req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			t.Fatal("unexpected maintenance endpoint")
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil || body["shared_key"] != "fixture-key" || body["deployment_id"] != "order" {
			t.Fatal("unexpected maintenance request")
		}
		code, data := answer(call)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "order", "v2", "test")}
	c.Record["phase"] = "draining"
	return c
}

func savedDrain(t *testing.T, c change) Record {
	t.Helper()
	r, err := loadRecord(c.directory, "order")
	if err != nil || r == nil {
		t.Fatal("load deployment", err)
	}
	return r
}

func drainNotes(r Record) []string {
	var notes []string
	for _, event := range snapshot(r)["events"].([]map[string]string) {
		if event["phase"] == "draining" {
			notes = append(notes, event["note"])
		}
	}
	return notes
}

func TestDrainReportsWhyTheNodeMustWait(t *testing.T) {
	for reason, note := range map[string]string{
		"another_node_in_maintenance": "other-node is being replaced",
		"calibrating":                 "the node is calibrating",
		"calibration_claimed":         "the node has a pending calibration claim",
		"benchmark_reserved":          "a benchmark has reserved lanes on this node",
		"maintenance_state_unknown":   "the orchestrator could not determine the maintenance state",
	} {
		t.Run(reason, func(t *testing.T) {
			calls := 0
			c := maintenanceFixture(t, func(call string) (int, string) {
				calls++
				if call != "cordon" || calls > 3 {
					t.Fatalf("unexpected call %s", call)
				}
				if calls < 3 {
					return 200, fmt.Sprintf(`{"status":"denied","reason":%q,"holder":"other-node"}`, reason)
				}
				return 200, `{"status":"granted","drained":true}`
			})
			if err := configuredEngine(false).drain(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			r := savedDrain(t, c)
			if r["phase"] != "swapping" || calls != 3 || !slices.Contains(drainNotes(r), "waiting for a maintenance slot because "+note) {
				t.Fatalf("missing reason after %d calls: %v", calls, drainNotes(r))
			}
		})
	}
}

func TestDrainShowsAffectedModelsAndBothRequestCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := maintenanceFixture(t, func(call string) (int, string) {
			calls++
			if call != "cordon" || calls > 121 {
				t.Fatalf("unexpected call %s", call)
			}
			if calls == 121 {
				return 200, `{"status":"granted","drained":true,"session_id":"old"}`
			}
			return 200, fmt.Sprintf(`{"status":"granted","sole_replica_models":["model-a","model-b"],"in_flight":{"orchestrator":%d,"worker":1}}`, 201-calls)
		})
		t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
		if err := configuredEngine(false).drain(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		r := savedDrain(t, c)
		if r["phase"] != "swapping" || r["session_before"] != "old" || r["drained_requests"] != 200.0 || drainSeconds(r) != 600 {
			t.Fatalf("lost initial workload or last session: %v", r)
		}
		if models, ok := r["sole_replica_models"].([]any); !ok || !slices.Equal(models, []any{"model-a", "model-b"}) {
			t.Fatal("lost models")
		}
		notes := drainNotes(r)
		if len(notes) != 22 || !strings.Contains(notes[0], "No other node serves model-a, model-b") ||
			notes[1] != "waiting for 200 active requests (200 tracked by the orchestrator, 1 on the worker)" ||
			notes[21] != "the node has drained after 600 s" {
			t.Fatalf("unexpected drain notes: %v", notes)
		}
	})
}

func TestNewCordonDiscardsModelsFromTheLostGrant(t *testing.T) {
	calls := 0
	c := maintenanceFixture(t, func(call string) (int, string) {
		calls++
		switch calls {
		case 1:
			return 200, `{"status":"granted","sole_replica_models":["old-model"]}`
		case 2:
			return 200, `{"status":"denied"}`
		case 3:
			return 200, `{"status":"granted","drained":true}`
		default:
			t.Fatalf("unexpected call %s", call)
			return 500, ""
		}
	})
	if err := configuredEngine(false).drain(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	r := savedDrain(t, c)
	if models, ok := reportFields(r)["sole_replica_models"].([]any); !ok || len(models) != 0 || calls != 3 {
		t.Fatalf("expected a fresh model list, got %v", models)
	}
}

func TestDrainTimeoutExplainsWhyTheContainerWasKept(t *testing.T) {
	for _, tc := range []struct {
		phase, reply, failure, reason string
		release                       bool
	}{
		{"turn", `{"status":"denied","reason":"another_node_in_maintenance","holder":"other-node"}`, "drain_blocked", "within 120 s because other-node is being replaced", false},
		{"busy", `{"status":"granted","in_flight":{"orchestrator":2,"worker":1}}`, "drain_timeout", "after 60 s the node still had 2 active requests (2 tracked by the orchestrator, 1 on the worker)", true},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, releases := 0, 0
				c := maintenanceFixture(t, func(call string) (int, string) {
					if call == "release" {
						releases++
						return 200, "{}"
					}
					n++
					if call != "cordon" || n > 2 {
						t.Fatalf("unexpected %s", call)
					}
					return 200, tc.reply
				})
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				t.Setenv("NODE_MANAGER_DRAIN_TIMEOUT_S", "60")
				t.Setenv("NODE_MANAGER_TURN_TIMEOUT_S", "120")
				c.Record["drain_requested_at"] = time.Now().Add(-119 * time.Second).Format(time.RFC3339)
				if tc.release {
					c.Record["cordoned_at"] = time.Now().Add(-59 * time.Second).Format(time.RFC3339)
				}
				if err := configuredEngine(false).drain(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				r := savedDrain(t, c)
				if r["failure"] != tc.failure || r["outcome"] != "failed" || n != 2 || (releases == 1) != tc.release || releases > 1 {
					t.Fatal("unexpected result", r, n, releases)
				}
				if msg := r.stringValue("message"); !strings.Contains(msg, tc.reason) || !strings.Contains(msg, "running container was not touched") {
					t.Error(msg)
				}
			})
		})
	}
}

func TestNonnegativeCountReadsTheWholeDecimalString(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  int
	}{
		{"3junk", 0}, {"08", 8}, {"1.5", 0}, {"  +09  ", 9}, {"-2", 0}, {"", 0},
		{"0x10", 0}, {"1 2", 0}, {nil, 0}, {1.5, 1}, {-2, 0}, {3, 3},
	} {
		if got := nonnegativeCount(tc.value); got != tc.want {
			t.Errorf("count for %#v = %d, want %d", tc.value, got, tc.want)
		}
	}
}
