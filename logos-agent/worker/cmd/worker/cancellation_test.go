package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
)

func TestCancelProtectsMemoryUntilTheContainerIsGone(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	row := record{"id": 42, "status": "running", "container_id": "box", "memory_mb": 512}
	a.sessions = []record{row}
	a.candidate = record{"id": 43, "model": "small"}
	a.containerState = "running"
	// The Core reservation disappears when the transition commits. The
	// scheduler can run before the worker gets the transition response.
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		res, err := a.store(req)
		if filepath.Base(req.URL.Path) == "transition_session" {
			if err := s.schedule(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(a.claims) != 0 || s.held() != 512 {
				t.Errorf("claim before stop: %v, held %d", a.claims, s.held())
			}
		}
		return res, err
	})
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if s.held() != 512 {
			t.Errorf("%s held %d", req.URL.Path, s.held())
		}
		return a.docker(req)
	})
	ok, err := s.cancel(t.Context(), 42)
	if !ok || err != nil || s.held() != 0 || !slices.Equal(a.actions, []string{"cancelled", "containers/box/stop", "containers/box"}) {
		t.Fatal(ok, err, s.held(), a.actions)
	}
	if err := s.schedule(t.Context()); err != nil || len(a.claims) != 1 {
		t.Fatal(err, a.claims)
	}
}

func TestCancelTransfersOnlyTheWinningReservation(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	row := record{"id": 42, "status": "queued"}
	a.sessions = []record{row}
	a.containerState = "running"
	var expected []string
	s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if filepath.Base(req.URL.Path) != "transition_session" {
			return a.store(req)
		}
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			return nil, err
		}
		expected = append(expected, stringAt(args, "expected_status"))
		if len(expected) == 1 {
			row["status"], row["memory_mb"] = "starting", 512
			return response(200, false), nil
		}
		if s.held() != 512 {
			t.Errorf("claimed memory not protected: %d", s.held())
		}
		row["status"] = "cancelled"
		return response(200, true), nil
	})
	ok, err := s.cancel(t.Context(), 42)
	if !ok || err != nil || s.held() != 0 || !slices.Equal(expected, []string{"queued", "starting"}) {
		t.Fatal(ok, err, s.held(), expected)
	}
}

func TestCancelRetriesFailedHelperCleanupBeforeReleasingMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.sessions = []record{{"id": 42, "status": "finalizing", "memory_mb": 512}}
		stops := 0
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1.45/containers/json" {
				labels := record{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "42", "logos.agent.helper": "finalize"}
				return response(200, []record{{"Id": "box", "State": "running", "Labels": labels}}), nil
			}
			if req.URL.Path == "/v1.45/containers/box/stop" {
				stops++
				if stops == 1 {
					return response(500, nil), nil
				}
			}
			return a.docker(req)
		})
		if _, err := s.cancel(t.Context(), 42); err == nil || s.held() != 512 {
			t.Fatal(err, s.held())
		}
		s.tasks.Wait()
		if stops != 2 || s.held() != 0 || !slices.Equal(a.actions, []string{"cancelled", "containers/box/stop", "containers/box"}) {
			t.Fatal(stops, s.held(), a.actions)
		}
	})
}

func TestCancelWaitsForALateContainerAndSweepsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.sessions = []record{{"id": 42, "status": "starting", "memory_mb": 512}}
		created := make(chan struct{})
		s.startJob(42, func(ctx context.Context) {
			<-ctx.Done()
			<-created
		})
		lists := 0
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1.45/containers/json" {
				lists++
				if lists == 1 {
					close(created)
					return response(200, []record{}), nil
				}
				labels := record{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "42", "logos.agent.helper": "prepare"}
				return response(200, []record{{"Id": "box", "State": "running", "Labels": labels}}), nil
			}
			return a.docker(req)
		})
		ok, err := s.cancel(t.Context(), 42)
		s.tasks.Wait()
		if !ok || err != nil || len(s.jobs) != 0 || s.held() != 0 || lists != 2 || !slices.Equal(a.actions, []string{"cancelled", "containers/box/stop", "containers/box"}) {
			t.Fatal(ok, err, lists, s.held(), a.actions)
		}
	})
}

func TestSupervisorCancellationRemovesTheContainerAndFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.sessions = []record{{"id": 42, "status": "running", "container_id": "box", "error": "cancel_requested: fixture"}}
		a.containerState = "running"
		removed := false
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/v1.45/containers/box/logs":
				return response(204, nil), nil
			case "/v1.45/containers/box/json":
				return response(200, record{"State": record{"Status": "running"}}), nil
			case "/v1.45/containers/box":
				removed = true
			case "/v1.45/containers/json":
				if removed {
					return response(200, []record{}), nil
				}
			}
			return a.docker(req)
		})
		s.startJob(42, func(ctx context.Context) { s.supervise(ctx, 42, "box") })
		s.tasks.Wait()
		if !removed || len(s.jobs) != 0 || s.held() != 0 || !slices.Equal(a.actions, []string{"cancelled", "containers/box/stop", "containers/box"}) {
			t.Fatal(removed, a.actions, s.held())
		}
	})
}
