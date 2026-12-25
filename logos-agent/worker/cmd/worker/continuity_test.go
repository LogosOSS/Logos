package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
)

func TestTerminalCleanupUsesCurrentState(t *testing.T) {
	for _, status := range []string{"paused", "cancelled"} {
		a := newAdmission(t)
		a.containerState = "exited"
		a.sessions = []record{{"id": 42, "status": status, "no_push": true, "container_id": "box"}}
		var want []string
		if status == "cancelled" {
			want = []string{"containers/box"}
		}
		if err := a.manager.recordOutcome(t.Context(), 42, 0, ""); err != nil || !slices.Equal(a.actions, want) {
			t.Fatal(err, a.actions)
		}
	}
}

func TestCancelOnlyMarkedRows(t *testing.T) {
	a := newAdmission(t)
	a.containerState = "exited"
	a.sessions = []record{{"id": 41, "status": "running", "error": "unrelated"}, {"id": 42, "status": "running", "error": "cancel_requested: requested", "container_id": "box"}, {"id": 43, "status": "finalizing", "error": "cancel_requested: requested"}}
	if err := a.manager.honorCancel(t.Context(), a.sessions); err != nil || a.sessions[0]["status"] != "running" || a.sessions[1]["status"] != "cancelled" || a.sessions[2]["status"] != "cancelled" {
		t.Fatal(err, a.sessions)
	}
}

func TestRecoveryResumesOnlyUnlaunchedClaims(t *testing.T) {
	for _, intent := range []bool{false, true} {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.sessions = []record{{"id": 42, "status": "starting", "no_push": true, "workspace_id": 3}}
		if intent {
			dir := filepath.Join(s.w.cfg.state, "42")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := markAgentCreation(dir); err != nil {
				t.Fatal(err)
			}
		}
		workspaceLookups := 0
		s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if filepath.Base(req.URL.Path) == "get_workspace" {
				workspaceLookups++
				// Stop the launch at the first preparation step.
				return response(200, nil), nil
			}
			return a.store(req)
		})
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/v1.45/containers/json" {
				t.Error(req.URL)
			}
			return response(200, []record{}), nil
		})
		if err := s.reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		s.tasks.Wait()
		if (workspaceLookups == 0) != intent || !slices.Equal(a.actions, []string{"failed"}) {
			t.Fatal(intent, workspaceLookups, a.actions)
		}
	}
}

func TestRecoveryClaimsRunningMetadataInOneTransition(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	t.Setenv("LOGOS_AGENT_BRANCH_PREFIX", "agent/")
	a.sessions = []record{{"id": 42, "status": "starting", "no_push": true, "workspace_name": "fixture"}}
	a.containerState = "running"
	var statuses []string
	transitions, inspections := 0, 0
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "get_session":
			return response(200, nil), nil
		case "sessions_in_status", "transition_session":
			b, err := io.ReadAll(req.Body)
			var args record
			if err != nil || json.Unmarshal(b, &args) != nil {
				return nil, io.ErrUnexpectedEOF
			}
			if args["target"] != nil {
				transitions++
				if args["target"] != "running" || args["container_id"] != "box" || args["branch_name"] != "agent/fixture/session-42" || len(statuses) != 4 {
					t.Error(args, statuses)
				}
			} else {
				statuses = append(statuses, stringAt(args, "status"))
			}
			req.Body = io.NopCloser(bytes.NewReader(b))
		}
		return a.store(req)
	})
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/box/logs":
			return response(204, nil), nil
		case "/v1.45/containers/box/json":
			inspections++
		}
		return a.docker(req)
	})
	if err := s.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.tasks.Wait()
	if transitions != 1 || inspections != 1 || !slices.Equal(a.actions, []string{"running"}) || !slices.Equal(statuses, []string{"starting", "running", "paused", "finalizing"}) {
		t.Fatal(transitions, inspections, a.actions, statuses)
	}
}

func TestRejectedSessionLaunchReleasesItsContainer(t *testing.T) {
	for _, scenario := range []string{"rejected start", "lost launch", "rejected start and removal"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { checkLaunch(t, scenario, false) })
		})
	}
}

func checkRejectedLaunch(t *testing.T, s *sessionManager, row record, scenario string) {
	lost := scenario == "lost launch"
	retry := scenario == "rejected start and removal"
	attempts := 0
	t.Helper()
	var seen []string
	s.ctx = t.Context()
	core := s.w.core.http.Transport
	docker := s.w.engine.http.Transport
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch filepath.Base(req.URL.Path) {
		case "transition_session":
			var data record
			if err := json.NewDecoder(req.Body).Decode(&data); err != nil {
				return nil, err
			}
			seen = append(seen, stringAt(data, "target"))
			return response(200, !lost), nil
		case "add_event":
			seen = append(seen, "event")
		}
		return core.RoundTrip(req)
	})
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/prepare":
			seen = append(seen, "remove prepare")
		case "/v1.45/containers/agent/start":
			seen = append(seen, "start agent")
			if lost {
				return response(204, nil), nil
			}
			return response(500, nil), nil
		case "/v1.45/containers/json":
			state := "created"
			if lost {
				state = "running"
			}
			labels := record{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "1"}
			return response(200, []record{{"Id": "agent", "State": state, "Labels": labels}}), nil
		case "/v1.45/containers/agent/stop":
			seen = append(seen, "stop agent")
			return response(204, nil), nil
		case "/v1.45/containers/agent":
			if req.Method != "DELETE" {
				t.Error(req.Method)
			}
			attempts++
			if retry {
				if s.held() != 128 {
					t.Error("released memory before confirmed removal", s.held())
				}
				if attempts == 1 {
					seen = append(seen, "removal failed")
					return response(500, nil), nil
				}
			}
			seen = append(seen, "remove agent")
			return response(204, nil), nil
		}
		return docker.RoundTrip(req)
	})
	s.launch(t.Context(), row)
	want := []string{"remove prepare", "start agent", "failed", "event", "remove agent"}
	if lost {
		want = []string{"remove prepare", "start agent", "running", "stop agent", "remove agent"}
	}
	if retry {
		if s.held() != 128 {
			t.Fatal("missing reservation during delayed cleanup", s.held())
		}
		want = slices.Insert(want, len(want)-1, "removal failed")
		s.tasks.Wait()
	}
	if !slices.Equal(seen, want) || s.held() != 0 || len(s.jobs) != 0 {
		t.Fatal(seen, s.held(), s.jobs)
	}
}

func TestCancellationOwnsSettlementBeforeStop(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	a.sessions = []record{{"id": 42, "status": "running", "no_push": false, "container_id": "box", "deploy_to_dev": true, "screenshot_paths": []any{"/overview"}}}
	a.containerState = "running"
	var events []string
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if filepath.Base(req.URL.Path) == "add_event" {
			var data struct{ Payload struct{ Status string } }
			if err := json.NewDecoder(req.Body).Decode(&data); err != nil {
				return nil, err
			}
			events = append(events, data.Payload.Status)
			return response(200, nil), nil
		}
		return a.store(req)
	})
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1.45/containers/box/stop" {
			if a.sessions[0]["status"] != "cancelled" {
				t.Fatal("stop before cancellation")
			}
			a.containerState = "exited"
			if err := s.recordOutcome(t.Context(), 42, 0, ""); err != nil {
				t.Fatal(err)
			}
		}
		return a.docker(req)
	})
	ok, err := s.cancel(t.Context(), 42)
	if !ok || err != nil || !slices.Equal(events, []string{"cancelled"}) || !slices.Contains(a.actions, "containers/box") || s.held() != 0 {
		t.Fatal(ok, err, events, a.actions, s.held())
	}
}

func TestFinalizingSessionDoesNotYieldToOperatorPause(t *testing.T) {
	a := newAdmission(t)
	a.mode = "paused"
	a.containerState = "running"
	a.sessions = []record{{"id": 42, "status": "finalizing", "container_id": "box", "model": "small"}}
	if err := a.manager.schedule(t.Context()); err != nil || len(a.actions) != 0 {
		t.Fatal(err, a.actions)
	}
	if err := a.manager.watchCapacity(t.Context()); err != nil || len(a.actions) != 0 {
		t.Fatal(err, a.actions)
	}
}
