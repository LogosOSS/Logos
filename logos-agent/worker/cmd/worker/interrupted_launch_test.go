package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

func TestCancelWaitsForAnInterruptedHelper(t *testing.T) {
	for _, tc := range []struct {
		phase, sessionState, window string
	}{
		{"prepare", "starting", "create"},
		{"prepare", "starting", "start"},
		{"finalize", "finalizing", "start"},
	} {
		t.Run(tc.phase+"/"+tc.window, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := newAdmission(t)
				s := a.manager
				s.ctx = t.Context()
				s.w.cfg.egressNet = "helper"
				a.sessions = []record{{"id": 42, "status": tc.sessionState, "memory_mb": 128}}
				entered, release := make(chan struct{}), make(chan struct{})
				late := func(req *http.Request) {
					close(entered)
					<-release
					if req.Context().Err() == nil {
						t.Error("helper was not cancelled")
					}
				}
				listed, started, removed := 0, false, false
				s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/v1.45/containers/create":
						var payload struct{ Labels map[string]string }
						if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
							return nil, err
						}
						if payload.Labels["logos.agent.helper"] != tc.phase || payload.Labels["logos.agent.session"] != "42" {
							t.Error(payload.Labels)
						}
						if tc.window == "create" {
							late(req)
						}
						return response(201, record{"Id": "helper"}), nil
					case "/v1.45/containers/helper/start":
						started = true
						if tc.window == "start" {
							late(req)
						}
						return response(204, nil), nil
					case "/v1.45/containers/json":
						listed++
						// The daemon completes the in-flight call after the first sweep.
						if listed == 1 {
							close(release)
						}
						return response(200, []record{}), nil
					case "/v1.45/containers/helper":
						if req.Method != "DELETE" || req.URL.Query().Get("force") != "true" || req.Context().Err() != nil || removed {
							t.Error("missing independent forced removal")
						}
						removed = true
						return response(204, nil), nil
					default:
						return a.docker(req)
					}
				})
				s.startJob(42, func(ctx context.Context) {
					j := jobFiles{id: 42, mb: 128, volume: "fixture", artBind: "/fixtures/artifacts"}
					err := s.runHelper(ctx, j, map[string]string{"LOGOS_SESSION_PHASE": tc.phase}, "helper", nil)
					if !errors.Is(err, context.Canceled) {
						t.Error(err)
					}
				})
				<-entered
				ok, err := s.cancel(t.Context(), 42)
				if !ok || err != nil || !removed || started != (tc.window == "start") || listed != 2 || s.held() != 0 || len(s.jobs) != 0 {
					t.Fatal(ok, err, started, removed, listed, s.held())
				}
			})
		})
	}
}

func TestCancelBeforePreparationCreatesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("LOGOS_AGENT_SESSION_UID", strconv.Itoa(os.Getuid()))
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		s.w.cfg.artVolume, s.w.cfg.stateVolume = "artifacts", "state"
		a.sessions = []record{{"id": 42, "status": "starting", "no_push": true}}
		reading, release := make(chan struct{}), make(chan struct{})
		s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch filepath.Base(req.URL.Path) {
			case "get_workspace":
				return response(200, record{"id": 4, "name": "fixture", "volume_name": "logos_agent_ws_test"}), nil
			case "last_session_branch":
				close(reading)
				<-release
				return response(200, nil), nil
			default:
				return a.store(req)
			}
		})
		sweeps := 0
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, "/v1.45/volumes/") {
				return response(200, record{"Mountpoint": "/fixtures/" + filepath.Base(req.URL.Path)}), nil
			}
			if req.URL.Path != "/v1.45/containers/json" {
				t.Error("unexpected container operation", req.URL.Path)
				return response(400, nil), nil
			}
			sweeps++
			if sweeps == 1 {
				close(release)
			}
			return response(200, []record{}), nil
		})
		s.startJob(42, func(ctx context.Context) {
			s.launch(ctx, record{"id": 42, "workspace_id": 4, "status": "starting", "no_push": true})
		})
		<-reading
		ok, err := s.cancel(t.Context(), 42)
		if !ok || err != nil || a.sessions[0]["status"] != "cancelled" || sweeps != 2 || len(s.jobs) != 0 {
			t.Fatal(ok, err, a.sessions, sweeps)
		}
	})
}
