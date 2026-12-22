package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSessionBudgetCountsOnlyRunningIntervals(t *testing.T) {
	for _, tc := range []struct {
		budget     string
		wantStop   time.Duration
		wantStatus string
	}{
		{"1", 6 * time.Second, "failed"},
		{"0", 0, "succeeded"},
		{"60", 65 * time.Second, "failed"},
	} {
		t.Run(tc.budget, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Setenv("LOGOS_AGENT_SESSION_TIMEOUT_S", tc.budget)
				a := newAdmission(t)
				s := a.manager
				row := record{"id": 42, "status": "paused", "container_id": "box", "no_push": true}
				a.sessions = []record{row}
				started := time.Now()
				var stopped time.Duration
				var message, reason string
				s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if filepath.Base(req.URL.Path) == "add_event" {
						var event struct {
							Kind    string
							Payload struct{ Message, Error string }
						}
						if err := json.NewDecoder(req.Body).Decode(&event); err != nil {
							return nil, err
						}
						if event.Kind == "error" {
							message = event.Payload.Message
						}
						if event.Kind == "status" {
							reason = event.Payload.Error
						}
						return response(200, nil), nil
					}
					return a.store(req)
				})
				s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					elapsed := time.Since(started)
					switch req.URL.Path {
					case "/v1.45/containers/box/logs":
						return response(204, nil), nil
					case "/v1.45/containers/box/json":
						state := "paused"
						if elapsed >= 5*time.Second {
							state = "running"
							row["status"] = "running"
						}
						if elapsed >= 10*time.Second && tc.budget == "0" || elapsed >= 75*time.Second {
							state = "exited"
						}
						return response(200, record{"State": record{"Status": state, "ExitCode": 0}}), nil
					case "/v1.45/containers/box/stop":
						stopped = elapsed
					}
					return a.docker(req)
				})
				s.supervise(t.Context(), 42, "box")
				if row["status"] != tc.wantStatus || stopped != tc.wantStop {
					t.Errorf("status %v, stopped at %v", row["status"], stopped)
				}
				if tc.wantStop != 0 && (message != "session exceeded "+tc.budget+"s, stopping" || !strings.Contains(reason, tc.budget+"s budget")) {
					t.Errorf("timeout event %q, reason %q", message, reason)
				}
			})
		})
	}
}
