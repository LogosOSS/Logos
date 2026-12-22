package main

import (
	"net/http"
	"slices"
	"testing"
)

// A rejected resume must not starve other work. A lost reply can also
// conceal a successful thaw, so require a fresh ownership check.
func TestAdmissionAfterRejectedResume(t *testing.T) {
	for _, tc := range []struct {
		name, failure, state string
		remote               bool
		wantClaims           int
	}{
		{"local connect", "/v1.45/networks/local/connect", "paused", false, 1},
		{"local thaw", "/v1.45/containers/box/unpause", "paused", false, 1},
		{"remote thaw", "/v1.45/containers/box/unpause", "paused", true, 1},
		{"reassigned", "/v1.45/containers/box/unpause", "paused", false, 0},
		{"ambiguous thaw", "/v1.45/containers/box/unpause", "running", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdmission(t)
			row := record{"id": 42, "status": "paused", "container_id": "box", "model": "small"}
			if tc.remote {
				row["inference_provider_id"] = 1
			}
			a.sessions = []record{row}
			a.candidate = record{"id": 44, "model": "small"}
			a.containerState = "paused"
			a.manager.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == tc.failure {
					a.containerState = tc.state
					if tc.name == "reassigned" {
						row["container_id"] = "different"
					}
					return response(500, record{"message": "refused"}), nil
				}
				return a.docker(req)
			})
			err := a.manager.schedule(t.Context())
			if err == nil || len(a.claims) != tc.wantClaims || row["status"] != "paused" || slices.Contains(a.actions, "containers/box/unpause") {
				t.Fatal(err, a.claims, row, a.actions)
			}
		})
	}
}

func TestAdmissionRejectsRevokedPausedSessionAndDrainsRunningOne(t *testing.T) {
	for _, state := range []string{"paused", "running"} {
		t.Run(state, func(t *testing.T) {
			a := newAdmission(t)
			row := record{"id": 42, "status": state, "container_id": "box", "model": "small"}
			a.sessions = []record{row}
			a.candidate = record{"id": 44, "model": "small"}
			a.containerState = state
			if state == "paused" {
				a.deployments = nil
			} else {
				a.mode = "draining"
			}
			if err := a.manager.schedule(t.Context()); err != nil || len(a.claims) != 0 || row["status"] != state || len(a.actions) != 0 {
				t.Fatal(err, a.claims, row, a.actions)
			}
		})
	}
}

func TestPauseWithoutAnAddressSkipsOnlyModelCancellation(t *testing.T) {
	a := newAdmission(t)
	row := record{"id": 42, "status": "running", "container_id": "box", "model": "small"}
	a.sessions = []record{row}
	a.containerState = "running"
	a.manager.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1.45/containers/box/json" {
			return response(500, nil), nil
		}
		return a.docker(req)
	})
	if err := a.manager.freeze(t.Context(), row, "test"); err != nil || row["status"] != "paused" || !slices.Equal(a.actions, []string{"containers/box/pause", "networks/local/disconnect", "paused"}) {
		t.Fatal(err, row, a.actions)
	}
}
