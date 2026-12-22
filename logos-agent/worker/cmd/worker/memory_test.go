package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A lost reply can leave the result unknown while the operator cancels.
// The exiting job and the cancellation must each release their own hold.
func TestCancelledOutcomeReleasesMemoryAfterLastSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		row := record{"id": 42, "status": "finalizing", "no_push": true, "memory_mb": 512, "container_id": "box"}
		a.sessions = []record{row}
		pending := make(chan struct{})
		var events []string
		s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch filepath.Base(req.URL.Path) {
			case "transition_session":
				var args record
				if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
					return nil, err
				}
				if args["target"] == "succeeded" {
					close(pending)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				if args["target"] != "cancelled" || args["expected_status"] != "finalizing" {
					t.Errorf("transition %v", args)
				}
				row["status"] = "cancelled"
				return response(200, true), nil
			case "add_event":
				var args struct{ Payload record }
				if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
					return nil, err
				}
				events = append(events, stringAt(args.Payload, "status"))
				return response(200, nil), nil
			}
			return a.store(req)
		})
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/v1.45/containers/json":
				return response(200, []record{}), nil
			case "/v1.45/containers/box/json":
				return response(404, nil), nil
			}
			t.Errorf("unexpected container operation %s", req.URL.Path)
			return response(400, nil), nil
		})
		s.startJob(42, func(ctx context.Context) { s.settle(ctx, row, 0, "") })
		<-pending
		ok, err := s.cancel(t.Context(), 42)
		s.tasks.Wait()
		if !ok || err != nil || s.held() != 0 || row["status"] != "cancelled" || !slices.Equal(events, []string{"cancelled"}) {
			t.Fatal(ok, err, s.held(), row["status"], events)
		}
	})
}

func TestSettlementRetainsMemoryUntilCleanupSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.sessions = []record{{"id": 42, "status": "running", "no_push": true, "memory_mb": 512, "container_id": "box"}}
		a.containerState = "running"
		attempts := 0
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if s.held() < 512 {
				t.Errorf("lost reservation before %s", req.URL.Path)
			}
			if req.URL.Path == "/v1.45/containers/box/stop" {
				attempts++
				if attempts == 1 {
					return response(500, nil), nil
				}
			}
			return a.docker(req)
		})
		if err := s.recordOutcome(t.Context(), 42, -1, "supervision failed"); err == nil || s.held() != 512 {
			t.Fatal(err, s.held())
		}
		s.tasks.Wait()
		if attempts != 2 || s.held() != 0 || !slices.Equal(a.actions, []string{"failed", "containers/box/stop", "containers/box"}) {
			t.Fatal(attempts, s.held(), a.actions)
		}
	})
}

func TestHelperRemovalFailureReservesMemoryUntilStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		states := []string{"running", "paused", "unknown", "exited"}
		probes := 0
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/v1.45/containers/create":
				return response(201, record{"Id": "helper"}), nil
			case "/v1.45/containers/helper/start":
				return response(204, nil), nil
			case "/v1.45/containers/helper":
				return response(500, nil), nil
			case "/v1.45/containers/helper/json":
				probes++
				if probes <= 2 {
					return response(500, nil), nil
				}
				if s.held() != 256 || probes > len(states)+2 {
					t.Errorf("probe %d held %d", probes, s.held())
					return response(404, nil), nil
				}
				time.Sleep(11 * time.Minute)
				return response(200, record{"State": record{"Status": states[probes-3]}}), nil
			}
			t.Errorf("unexpected operation %s", req.URL.Path)
			return response(400, nil), nil
		})
		j := jobFiles{id: 42, mb: 256}
		err := s.runHelper(t.Context(), j, map[string]string{"LOGOS_SESSION_PHASE": "screenshot", "page": "https://dev.example.invalid/overview", "output": "/artifacts/screenshots/overview.png"}, s.w.cfg.egressNet, nil)
		if err == nil || s.held() != 256 {
			t.Fatal(err, s.held())
		}
		s.tasks.Wait()
		if probes != len(states)+2 || s.held() != 0 {
			t.Fatal(probes, s.held())
		}
	})
}

// A screenshot consumes the same budget as a new claim and cannot wait
// forever when the operator limits leave no room.
func TestHoldDeadlineAndIndependentOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.candidate = record{"id": 43, "model": "small-v1"}
		release, err := s.holdCapture(t.Context(), 512)
		if err != nil || s.held() != 512 {
			t.Fatal(err, s.held())
		}
		if err = s.schedule(t.Context()); err != nil || len(a.claims) != 0 {
			t.Fatal(err, a.claims)
		}
		if _, err = s.holdCapture(t.Context(), 128); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		winner := s.holdMemory(256)
		release()
		release()
		if s.held() != 256 {
			t.Fatal(s.held())
		}
		winner()
		if err = s.schedule(t.Context()); err != nil || len(a.claims) != 1 || s.held() != 0 {
			t.Fatal(err, a.claims, s.held())
		}
	})
}

func TestCancellationLosesWithoutReleasingAnotherHold(t *testing.T) {
	for _, status := range []string{"queued", "running", "finalizing"} {
		t.Run(status, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			row := record{"id": 42, "status": status, "memory_mb": 512, "container_id": "box"}
			a.sessions = []record{row}
			winner := s.holdMemory(128)
			defer winner()
			want := 640
			if status == "queued" {
				want = 128
			}
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch filepath.Base(req.URL.Path) {
				case "transition_session":
					if s.held() != want {
						t.Errorf("wrong hold during transition: %d", s.held())
					}
					row["status"] = "failed"
					return response(200, false), nil
				case "add_event":
					t.Error("lost cancellation emitted an event")
				}
				return a.store(req)
			})
			if ok, err := s.cancel(t.Context(), 42); ok || err != nil || s.held() != 128 || len(a.actions) != 0 {
				t.Fatal(ok, err, s.held(), a.actions)
			}
		})
	}
}

func TestOutcomeLosesToPauseOrCancellation(t *testing.T) {
	for _, state := range []string{"paused", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			row := record{"id": 42, "status": "running", "no_push": false, "container_id": "box", "deploy_to_dev": true, "screenshot_paths": []any{"/overview"}}
			a.sessions = []record{row}
			a.containerState = "exited"
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch filepath.Base(req.URL.Path) {
				case "transition_session":
					row["status"] = state
					return response(200, false), nil
				case "add_event":
					t.Error("a lost finalization claim emitted an event")
				}
				return a.store(req)
			})
			err := s.recordOutcome(t.Context(), 42, 0, "")
			var want []string
			if state == "cancelled" {
				want = []string{"containers/box"}
			}
			if err != nil || s.held() != 0 || !slices.Equal(a.actions, want) {
				t.Fatal(err, s.held(), a.actions)
			}
		})
	}
}
