package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestMaintenanceRequestContract(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := maintenanceFixture(t, func(string) (int, string) { t.Fatal("unexpected fallback"); return 500, "" })
		t.Setenv("NODE_MANAGER_ORCHESTRATOR_TIMEOUT_S", "7")
		for _, call := range []string{"cordon", "status", "release", "report"} {
			expected := Record{"shared_key": "fixture-key", "deployment_id": "order"}
			args := Record{"shared_key": "other", "deployment_id": "other"}
			if call == "report" {
				for k, v := range (Record{"tag": "v2", "outcome": "succeeded", "drained_requests": 3.0}) {
					expected[k] = v
					args[k] = v
				}
			}
			http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				var body Record
				deadline, _ := req.Context().Deadline()
				if req.URL.Path != "/logosdb/providers/logosnode/node-maintenance/"+call || req.Method != "POST" || req.Header.Get("Content-Type") != "application/json" {
					t.Fatal("incorrect endpoint or header", call)
				}
				if time.Until(deadline) != 7*time.Second || json.NewDecoder(req.Body).Decode(&body) != nil || !reflect.DeepEqual(body, expected) {
					t.Fatal("incorrect maintenance call", call)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"granted"}`))}, nil
			})
			if _, err := maintenanceOnce(t.Context(), call, c, args); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestMaintenanceRetryPolicy(t *testing.T) {
	var code int
	var body string
	c := maintenanceFixture(t, func(string) (int, string) { return code, body })
	check := func(call string, retry bool, contains string) {
		t.Helper()
		_, err := maintenanceOnce(t.Context(), call, c, nil)
		if err == nil || maintenanceRetryable(err) != retry || !strings.Contains(err.Error(), contains) || len(err.Error()) > 300 || strings.Contains(err.Error(), "fixture-key") {
			t.Fatalf("invalid error or retry flag for %s status %d", call, code)
		}
	}
	body = `{"detail":"unavailable fixture-key ` + strings.Repeat("x", 5000) + `"}`
	for _, code = range []int{400, 401, 403, 404, 422, 429, 500, 502, 503} {
		check("cordon", code == 429 || code >= 500, fmt.Sprintf("%d: unavailable", code))
	}
	check("report", true, "503")
	code = 200
	body = "not JSON"
	check("cordon", true, "not JSON")
	body = `["granted"]`
	check("cordon", false, "not a JSON object")
	body = `{"status":"maybe"}`
	check("cordon", false, "maybe")
	for _, cause := range []error{errors.New("offline"), context.DeadlineExceeded} {
		http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) { req.Body.Close(); return nil, cause })
		check("cordon", true, cause.Error())
	}
}

func TestMaintenanceNeedsBothHTTPAddressAndKey(t *testing.T) {
	t.Setenv("NODE_MANAGER_KIND", "worker")
	for _, tc := range []struct{ url, key string }{
		{"", ""}, {"", "fixture-key"}, {"https://control.invalid", ""}, {"file:///unused", "fixture-key"},
	} {
		t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", tc.url)
		t.Setenv("NODE_MANAGER_NODE_KEY", tc.key)
		if maintenanceEnabled() {
			t.Fatal("accepted unusable configuration")
		}
	}
}

func TestMaintenanceReleaseAfterTerminalOutcome(t *testing.T) {
	for _, name := range []string{"retry", "expired", "internal error"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				c := maintenanceFixture(t, func(call string) (int, string) {
					if call != "release" {
						t.Fatal("unexpected", call)
					}
					calls++
					if name == "expired" || name == "retry" && calls < 3 {
						return 503, `{"detail":"unavailable"}`
					}
					return 200, "{}"
				})
				var logs bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&logs)
				defer log.SetOutput(previous)
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				t.Setenv("NODE_MANAGER_ORCHESTRATOR_RETRY_WINDOW_S", "20")
				c.Record["cordoned_at"] = utcNow()
				if name == "internal error" {
					c.Record["attempts"] = 2
					if err := c.save(); err != nil {
						t.Fatal(err)
					}
					recordError(t.Context(), c, configuredEngine(false), errors.New("fixture error"))
					assertRecord(t, c.directory, "order", "failed", "internal_error")
					if calls != 1 {
						t.Fatal(calls)
					}
				} else {
					if err := c.finish("succeeded", "", "done"); err != nil {
						t.Fatal(err)
					}
					assertRecord(t, c.directory, "order", "succeeded", "")
					if name == "expired" && (calls != 5 || !strings.Contains(logs.String(), "expire automatically")) {
						t.Fatal(calls, logs.String())
					}
					if name == "retry" && calls != 3 {
						t.Fatal(calls)
					}
				}
				if savedDrain(t, c)["cordon_released_at"] == nil || strings.Contains(logs.String(), "fixture-key") {
					t.Fatal("wrong release state or log")
				}
			})
		})
	}
}

func TestMaintenanceReconnectWhilePreviouslyOffline(t *testing.T) {
	for _, code := range []int{200, 403} {
		calls := 0
		c := maintenanceFixture(t, func(call string) (int, string) {
			if call == "cordon" {
				return 200, `{"status":"granted","online":false,"drained":true,"session_id":null}`
			}
			if call != "status" {
				t.Fatal("unexpected", call)
			}
			calls++
			return code, `{"online":true,"session_id":"first","first_status_received":true}`
		})
		if err := configuredEngine(false).drain(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		if c.Record["session_before"] != nil {
			t.Fatal("expected offline session")
		}
		c.Record["phase"] = "verifying"
		if err := verifyReconnect(t.Context(), c); err != nil || calls != 1 {
			t.Fatal(err, calls)
		}
		if err := c.save(); err != nil {
			t.Fatal(err)
		}
		ev := snapshot(savedDrain(t, c))["events"].([]map[string]string)
		if strings.Contains(ev[len(ev)-1]["note"], "was not checked") != (code == 403) {
			t.Fatal("missing verification outcome")
		}
	}
}

func TestGrantedCordonPreservesNodeState(t *testing.T) {
	c := maintenanceFixture(t, func(string) (int, string) {
		return 200, `{"status":"granted","online":true,"drained":false,"session_id":"previous","in_flight":{"orchestrator":2,"worker":1},"sole_replica_models":["model-a","model-b"]}`
	})
	reply, err := maintenanceOnce(t.Context(), "cordon", c, nil)
	if err != nil || reply["status"] != "granted" || reply["online"] != true || reply["drained"] != false || reply["session_id"] != "previous" {
		t.Fatal("missing node state", err)
	}
	if !reflect.DeepEqual(reply["in_flight"], map[string]any{"orchestrator": 2.0, "worker": 1.0}) || !reflect.DeepEqual(reply["sole_replica_models"], []any{"model-a", "model-b"}) {
		t.Fatal("missing workload or model list")
	}
}

func TestDaemonWarnsOnceAboutUnusableMaintenanceAddress(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", fakeDocker(t, "exit 1"))
	t.Setenv("NODE_MANAGER_LOGOS_URL", "")
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "file:///unused")
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // Only startup should run.
	if code := serveDaemon(ctx); code != 0 {
		t.Fatal(code)
	}
	if strings.Count(logs.String(), "Draining requires an HTTP or HTTPS address") != 1 || strings.Contains(logs.String(), "fixture-key") {
		t.Fatal("expected a single warning without the key")
	}
}
