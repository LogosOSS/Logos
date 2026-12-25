package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Both rows were running at the last inventory. Docker can still refuse a
// pause, or stop replying, while the other session needs to yield its slot.
func twoRunningSessions(t *testing.T, first func(*http.Request) (*http.Response, error)) *admissionFixture {
	t.Helper()
	a := newAdmission(t)
	a.mode, a.containerState = "paused", "running"
	a.sessions = []record{
		{"id": 41, "status": "running", "no_push": true, "container_id": "first"},
		{"id": 42, "status": "running", "no_push": true, "container_id": "box"},
	}
	// The in-memory Core fixture shares mutable session records.
	var mu sync.Mutex
	a.manager.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		return a.store(req)
	})
	rows := make([]containerRow, 0, len(a.sessions))
	for _, r := range a.sessions {
		labels := map[string]string{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": fmt.Sprint(r["id"])}
		rows = append(rows, containerRow{ID: stringAt(r, "container_id"), State: "running", Labels: labels})
	}
	a.manager.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		switch req.URL.Path {
		case "/v1.45/containers/json":
			return response(200, rows), nil
		case "/v1.45/containers/first/pause":
			return first(req)
		default:
			mu.Lock()
			defer mu.Unlock()
			return a.docker(req)
		}
	})
	return a
}

func checkOnlySecondPaused(t *testing.T, a *admissionFixture) {
	t.Helper()
	if a.sessions[0]["status"] != "running" || a.sessions[1]["status"] != "paused" || !slices.Equal(a.actions, []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}) {
		t.Errorf("wrong pause outcomes: %v, %v", a.sessions, a.actions)
	}
	if _, err := os.Stat(filepath.Join(a.manager.w.cfg.state, "41", "interruptions")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unconfirmed pause left a marker: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(a.manager.w.cfg.state, "42", "interruptions")); err != nil || string(b) != "paused\n" {
		t.Errorf("second pause marker: %q, %v", b, err)
	}
}

func TestPauseRaceDoesNotMarkOrBlockOtherSessions(t *testing.T) {
	for _, code := range []int{404, 409} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			attempted := false
			a := twoRunningSessions(t, func(*http.Request) (*http.Response, error) {
				attempted = true
				return response(code, nil), nil
			})
			if err := a.manager.watchCapacity(t.Context()); err != nil || !attempted {
				t.Errorf("pause attempted %v, error %v", attempted, err)
			}
			checkOnlySecondPaused(t, a)
		})
	}
}

func TestShutdownOneSlowPauseDoesNotBlockOtherSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempted := false
		a := twoRunningSessions(t, func(req *http.Request) (*http.Response, error) {
			attempted = true
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		s := a.manager
		s.ctx, s.stopCalls = context.WithCancel(t.Context())
		start := time.Now()
		s.stop()
		if !attempted || time.Since(start) > 20*time.Second {
			t.Fatal(attempted, time.Since(start))
		}
		checkOnlySecondPaused(t, a)
	})
}

func TestShutdownWithUnavailableSessionStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx, s.stopCalls = context.WithCancel(t.Context())
		a.containerState = "running"
		reads := 0
		s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if filepath.Base(req.URL.Path) != "get_session" {
				t.Errorf("unexpected request %s", req.URL)
			}
			reads++
			return response(503, nil), nil
		})
		start := time.Now()
		s.stop()
		if reads == 0 || len(a.actions) != 0 || time.Since(start) > 20*time.Second {
			t.Fatal(reads, a.actions, time.Since(start))
		}
	})
}

func TestPauseSurvivesUnwritableMarker(t *testing.T) {
	for _, step := range []string{"operator", "shutdown"} {
		t.Run(step, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			a.mode, a.containerState = "paused", "running"
			a.sessions = []record{{"id": 42, "status": "running", "container_id": "box", "no_push": true}}
			if step == "operator" {
				s.w.cfg.state = filepath.Join(s.w.cfg.state, "\x00bad")
				if err := s.watchCapacity(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.MkdirAll(filepath.Join(s.w.cfg.state, "42", "interruptions"), 0700); err != nil {
					t.Fatal(err)
				}
				s.ctx, s.stopCalls = context.WithCancel(t.Context())
				s.stop()
			}
			if a.sessions[0]["status"] != "paused" || !slices.Equal(a.actions, []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}) {
				t.Fatal(a.sessions, a.actions)
			}
		})
	}
}

func TestCancelCallerCanLeaveWhileWorkerFinishesCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx = t.Context()
		a.sessions = []record{{"id": 42, "status": "starting", "memory_mb": 512}}
		stopped, release := make(chan struct{}), make(chan struct{})
		s.startJob(42, func(ctx context.Context) {
			<-ctx.Done()
			close(stopped)
			<-release
		})
		s.w.engine.http.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return response(200, []record{}), nil })
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := s.cancel(ctx, 42); done <- err }()
		<-stopped
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || s.held() != 512 {
			t.Errorf("caller returned %v, held %d", err, s.held())
		}
		close(release)
		s.tasks.Wait()
		if len(s.jobs) != 0 || s.held() != 0 || a.sessions[0]["status"] != "cancelled" {
			t.Fatal(s.jobs, s.held(), a.sessions)
		}
	})
}

func TestShutdownSkipsSupersededContainer(t *testing.T) {
	for _, status := range []string{"starting", "running"} {
		t.Run(status, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx, s.stopCalls = context.WithCancel(t.Context())
			a.containerState = "running"
			a.sessions = []record{{"id": 42, "status": status, "no_push": true, "container_id": "replacement"}}
			s.stop()
			if len(a.actions) != 0 || a.sessions[0]["status"] != status {
				t.Fatal(a.actions, a.sessions)
			}
		})
	}
}

func TestPauseReportsDaemonFailureWithoutMarkingSession(t *testing.T) {
	a := newAdmission(t)
	a.mode, a.containerState = "paused", "running"
	a.sessions = []record{{"id": 42, "status": "running", "no_push": true, "container_id": "box"}}
	a.manager.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1.45/containers/box/pause" {
			return response(500, nil), nil
		}
		return a.docker(req)
	})
	err := a.manager.watchCapacity(t.Context())
	if !statusIs(err, 500) || len(a.actions) != 0 || a.sessions[0]["status"] != "running" {
		t.Fatal(err, a.actions, a.sessions)
	}
	if _, err := os.Stat(filepath.Join(a.manager.w.cfg.state, "42", "interruptions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker after failed pause: %v", err)
	}
}

func TestSchedulerRetriesAfterFailedPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newAdmission(t).manager
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if filepath.Base(req.URL.Path) != "get_controls" {
				t.Fatalf("unexpected operation %s", req.URL)
			}
			attempts++
			if attempts == 2 {
				cancel()
			}
			return response(422, nil), nil
		})
		start := time.Now()
		runEvery(ctx, time.Second, s.schedule)
		if attempts != 2 || time.Since(start) != time.Second {
			t.Fatal(attempts, time.Since(start))
		}
	})
}
