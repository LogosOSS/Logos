package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestCLIOutcomeAfterWorkerHealthDecision(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, image string
		failure              any
		drain                bool
	}{
		{"healthy without drain", "succeeded", "new", nil, false},
		{"failed health check", "rolled_back", "old", "verify_failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cordons, releases int
			maintenanceFixture(t, func(call string) (int, string) {
				switch call {
				case "cordon":
					cordons++
					return 200, `{"status":"granted","drained":true,"session_id":"previous"}`
				case "release":
					releases++
					return 200, "{}"
				default:
					t.Fatalf("unexpected maintenance action %s", call)
					return 500, ""
				}
			})
			f := newWorkerFixture(t)
			t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
			if tc.drain {
				t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "true")
				t.Setenv("REJECT", "true")
			} else {
				t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "false")
			}
			var reports []Record
			interceptReports(t, func(_ context.Context, body Record) (*http.Response, error) {
				reports = append(reports, body)
				return reportReply(200, `{"status":"accepted"}`)
			})
			order := workerOrder("order", "v2")
			saved := f.run(t, order, tc.outcome)
			f.check(t, "running", tc.image)
			reportFinished(t.Context())
			reportFinished(t.Context())
			if len(reports) != 1 || savedDrain(t, order)["reported_at"] == nil {
				t.Fatal("expected a single result with a persisted receipt", reports)
			}
			body := reports[0]
			if body["outcome"] != tc.outcome || body["failure"] != tc.failure || body["message"] != saved["message"] {
				t.Fatal("result does not match the saved record", body)
			}
			if tc.drain {
				if cordons != 1 || releases != 1 || !strings.Contains(body.stringValue("message"), "unhealthy") {
					t.Fatal("missing probe failure or drain lifecycle", body, cordons, releases)
				}
			} else if cordons != 0 || releases != 0 || body["drained_requests"] != nil || body["drain_seconds"] != nil {
				t.Fatal("unexpected drain activity or counters", body, cordons, releases)
			}
		})
	}
}
