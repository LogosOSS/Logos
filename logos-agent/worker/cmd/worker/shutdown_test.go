package main

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestShutdownFreezesLiveSessionsBeforeHandover(t *testing.T) {
	for _, tc := range []struct {
		status      string
		wantStatus  string
		wantActions []string
	}{
		{"starting", "starting", []string{"containers/box/pause"}},
		{"running", "paused", []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}},
		{"cancelled", "cancelled", nil},
	} {
		t.Run(tc.status, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx, s.stopCalls = context.WithCancel(t.Context())
			row := record{"id": 42, "status": tc.status, "no_push": true}
			if tc.status != "starting" {
				row["container_id"] = "box"
			}
			a.sessions = []record{row}
			a.containerState = "running"
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1.45/containers/json" {
					return a.docker(req)
				}
				container := func(id, state, extra string) containerRow {
					labels := map[string]string{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "42"}
					if extra != "" {
						labels[extra] = "true"
					}
					return containerRow{ID: id, State: state, Labels: labels}
				}
				return response(200, []containerRow{
					container("helper", "running", "logos.agent.helper"),
					container("capture", "running", "logos.agent.screenshot"),
					container("old", "exited", ""),
					container("box", "running", ""),
				}), nil
			})
			// After Docker start, the session may still have no supervisor or stored container ID.
			s.stop()
			if !slices.Equal(a.actions, tc.wantActions) || row["status"] != tc.wantStatus {
				t.Fatal(a.actions, row)
			}
		})
	}
}

func TestShutdownBoundsAnUnresponsivePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		s.ctx, s.stopCalls = context.WithCancel(t.Context())
		a.sessions = []record{{"id": 42, "status": "running", "no_push": true, "container_id": "box"}}
		a.containerState = "running"
		attempted := false
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1.45/containers/box/pause" {
				attempted = true
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return a.docker(req)
		})
		start := time.Now()
		s.stop()
		if !attempted || time.Since(start) > 20*time.Second || len(a.actions) != 0 {
			t.Fatal(attempted, time.Since(start), a.actions)
		}
	})
}
