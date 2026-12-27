package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRecoveryFailsAnUnstartedContainerWithoutBlockingTheWorker(t *testing.T) {
	for _, status := range []string{"starting", "running", "paused", "finalizing"} {
		t.Run(status, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			row := record{"id": 42, "status": status, "no_push": true, "memory_mb": 128}
			if status != "starting" {
				row["container_id"] = "box"
			}
			a.sessions = []record{row}
			a.containerState = "created"
			var failures []string
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if filepath.Base(req.URL.Path) != "add_event" {
					return a.store(req)
				}
				var event struct {
					Kind    string
					Payload struct {
						Status, Error string
						ExitCode      *int `json:"exit_code"`
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&event); err != nil {
					return nil, err
				}
				if event.Kind == "status" {
					if event.Payload.Status != "failed" || event.Payload.ExitCode != nil {
						t.Errorf("unexpected event %+v", event)
					}
					failures = append(failures, event.Payload.Error)
				}
				return response(200, nil), nil
			})
			starts, removals := 0, 0
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1.45/containers/box/start":
					starts++
					return response(500, nil), nil
				case "/v1.45/containers/box":
					if req.Method != "DELETE" || req.URL.Query().Get("force") != "true" {
						t.Errorf("unexpected removal %s %s", req.Method, req.URL)
					}
					removals++
				case "/v1.45/containers/json":
					if removals != 0 {
						return response(200, []record{}), nil
					}
				}
				return a.docker(req)
			})
			err := s.reconcile(t.Context())
			s.tasks.Wait()
			wantStarts, reason := 0, "never started"
			if status == "starting" {
				wantStarts, reason = 1, "could not start recovered container"
			}
			if err != nil || row["status"] != "failed" || starts != wantStarts || removals != 1 || s.held() != 0 || len(s.jobs) != 0 {
				t.Fatalf("reconcile %v, row %v, starts %d, removals %d, held %d", err, row, starts, removals, s.held())
			}
			if len(failures) != 1 || !strings.Contains(failures[0], reason) {
				t.Fatalf("expected one failure explaining %q, got %v", reason, failures)
			}
		})
	}
}

func TestRecoveryStopsTheContainerAfterLosingTheStartingRow(t *testing.T) {
	for _, state := range []string{"created", "running"} {
		t.Run(state, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			a.containerState = state
			a.sessions = []record{{"id": 42, "status": "starting", "no_push": true, "workspace_name": "fixture"}}
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if filepath.Base(req.URL.Path) != "transition_session" {
					return a.store(req)
				}
				var update record
				if err := json.NewDecoder(req.Body).Decode(&update); err != nil {
					return nil, err
				}
				if update["target"] != "running" || update["container_id"] != "box" || update["branch_name"] != branchName(42, "fixture") {
					t.Error(update)
				}
				a.actions = append(a.actions, "lost")
				return response(200, false), nil
			})
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1.45/containers/box/start" {
					a.actions = append(a.actions, "start")
					return response(204, nil), nil
				}
				return a.docker(req)
			})
			if err := s.reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			s.tasks.Wait()
			want := []string{"lost", "containers/box/stop", "containers/box"}
			if state == "created" {
				want = append([]string{"start"}, want...)
			}
			if !slices.Equal(a.actions, want) || len(s.jobs) != 0 {
				t.Fatal(a.actions, s.jobs)
			}
		})
	}
}

func TestRecoveryKeepsTheClaimUntilTheContainerStateIsKnown(t *testing.T) {
	for _, fault := range []string{"shutdown", "lost response", "failed removal"} {
		t.Run(fault, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.ctx = ctx
			a.containerState = "created"
			row := record{"id": 42, "status": "starting", "no_push": true}
			a.sessions = []record{row}
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1.45/containers/box/start":
					switch fault {
					case "shutdown":
						cancel()
						return nil, req.Context().Err()
					case "lost response":
						return nil, io.ErrUnexpectedEOF
					default:
						return response(500, nil), nil
					}
				case "/v1.45/containers/box":
					if fault != "failed removal" {
						t.Errorf("removed after %s", fault)
					}
					return response(500, nil), nil
				}
				return a.docker(req)
			})
			err := s.reconcile(ctx)
			s.tasks.Wait()
			if err == nil || len(a.actions) != 0 || row["status"] != "starting" {
				t.Fatal(err, a.actions, row)
			}
		})
	}
}

func TestRecoveryProtectsDetachedManualSessions(t *testing.T) {
	for _, status := range []string{"starting", "running", "paused", "finalizing"} {
		t.Run(status, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			a.containerState = "running"
			if status == "paused" {
				a.containerState = "paused"
			}
			row := record{"id": 42, "workspace_id": 3, "container_id": "box", "status": status, "no_push": false,
				"repo_slug": "example/project", "repo_url": "https://github.com/example/project.git", "team_repository_id": nil}
			a.sessions = []record{row}
			err := s.reconcile(t.Context())
			s.tasks.Wait()
			if err == nil || !strings.Contains(err.Error(), "no repository link") || len(a.actions) != 0 || row["status"] != status {
				t.Fatalf("recovery of a detached session: %v, actions %v, status %v", err, a.actions, row["status"])
			}
		})
	}
}
