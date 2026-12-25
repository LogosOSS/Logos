package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestAnalysisCancellationBeforeCheckout(t *testing.T) {
	t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	s.w.cfg.artVolume, s.w.cfg.stateVolume = "artifacts", "state"
	row := record{"id": 42, "status": "starting", "workspace_id": 4, "trigger_kind": "analysis", "no_push": true,
		"team_repository_id": 7, "repo_slug": "example/project", "repo_url": "https://github.com/example/project.git"}
	a.sessions = []record{row}
	lookups := 0
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "get_workspace":
			return response(200, record{"id": 4, "name": "fixture", "volume_name": "logos_agent_ws_test"}), nil
		case "last_session_branch":
			return response(200, nil), nil
		case "get_session":
			lookups++
			if lookups == 2 {
				row["error"] = "cancel_requested: repository link removed or retargeted"
			}
		case "analysis_checkout_key":
			t.Error("attempted checkout after cancellation")
			return response(403, nil), nil
		}
		return a.store(req)
	})
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/v1.45/volumes/") {
			return response(200, record{"Mountpoint": "/fixtures/" + filepath.Base(req.URL.Path)}), nil
		}
		if req.URL.Path != "/v1.45/containers/json" {
			t.Error("unexpected container operation", req.URL.Path)
			return response(400, nil), nil
		}
		return response(200, []record{}), nil
	})
	s.startJob(42, func(ctx context.Context) { s.launch(ctx, row) })
	s.tasks.Wait()
	if !slices.Equal(a.actions, []string{"cancelled"}) || s.held() != 0 || len(s.jobs) != 0 {
		t.Fatal(row, a.actions, s.held())
	}
}

func exitedSession(t *testing.T, status string, exitCode int) *admissionFixture {
	t.Helper()
	a := newAdmission(t)
	a.manager.ctx = t.Context()
	a.containerState = "exited"
	a.sessions = []record{{"id": 42, "status": status, "container_id": "box", "no_push": true, "memory_mb": 128}}
	removed := false
	a.manager.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/box/logs":
			return response(204, nil), nil
		case "/v1.45/containers/box/json":
			return response(200, record{"State": record{"Status": "exited", "ExitCode": exitCode}}), nil
		case "/v1.45/containers/box":
			removed = true
		case "/v1.45/containers/json":
			if removed {
				return response(200, []record{}), nil
			}
		}
		return a.docker(req)
	})
	return a
}

func TestPausedSessionWithConfirmedExit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
		want     []string
	}{
		{"restart", 0, []string{"running", "finalizing", "succeeded", "containers/box"}},
		{"resume", 0, []string{"running", "finalizing", "succeeded", "containers/box"}},
		{"failed", 1, []string{"failed", "containers/box"}},
		{"competing cancellation", 0, []string{"containers/box"}},
		{"competing resume", 0, []string{"finalizing", "succeeded", "containers/box"}},
		{"different container", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := exitedSession(t, "paused", tc.exitCode)
			s := a.manager
			row := a.sessions[0]
			if tc.name == "different container" {
				row["container_id"] = "replacement"
			}
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if filepath.Base(req.URL.Path) != "transition_session" {
					return a.store(req)
				}
				var fields record
				if err := json.NewDecoder(req.Body).Decode(&fields); err != nil {
					t.Error(err)
					return response(400, nil), nil
				}
				if fields["expected_status"] != row["status"] {
					t.Error("transition without ownership check", fields)
				}
				if tc.name == "competing cancellation" {
					row["status"] = "cancelled"
					return response(200, false), nil
				}
				if tc.name == "competing resume" && row["status"] == "paused" {
					row["status"] = "running"
					return response(200, false), nil
				}
				row["status"] = fields["target"]
				a.actions = append(a.actions, stringAt(fields, "target"))
				return response(200, true), nil
			})
			if tc.name == "restart" || tc.name == "different container" {
				if err := s.reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if ok, err := s.resume(t.Context(), row, "eligible"); err != nil || ok {
				t.Fatal(ok, err)
			}
			s.tasks.Wait()
			if !slices.Equal(a.actions, tc.want) || s.held() != 0 || len(s.jobs) != 0 {
				t.Fatal(row, a.actions, s.held())
			}
		})
	}
}

func TestAnalysisCancellationBeforeSettlement(t *testing.T) {
	for _, stage := range []string{"exit", "settlement", "finalizing"} {
		t.Run(stage, func(t *testing.T) {
			a := exitedSession(t, "running", 0)
			s := a.manager
			row := a.sessions[0]
			row["trigger_kind"] = "analysis"
			if stage == "finalizing" {
				row["status"] = "finalizing"
			}
			lookups := 0
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch filepath.Base(req.URL.Path) {
				case "get_session":
					lookups++
					if stage != "settlement" || lookups > 1 {
						row["error"] = "cancel_requested: repository link removed or retargeted"
					}
				case "mark_analysis_failed", "submit_analysis":
					t.Error("processed an analysis after cancellation")
					return response(200, nil), nil
				}
				return a.store(req)
			})
			s.startJob(42, func(ctx context.Context) {
				if stage == "finalizing" {
					s.settle(ctx, row, 0, "")
				} else {
					s.supervise(ctx, 42, "box")
				}
			})
			s.tasks.Wait()
			if row["status"] != "cancelled" || !slices.Equal(a.actions, []string{"cancelled", "containers/box"}) || s.held() != 0 || len(s.jobs) != 0 {
				t.Fatal(row, a.actions, s.held())
			}
		})
	}
}
