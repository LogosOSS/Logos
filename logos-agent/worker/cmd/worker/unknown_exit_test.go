package main

import (
	"net/http"
	"slices"
	"testing"
)

func TestMissingExitCodeCannotAuthorizeSuccess(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state record
	}{
		{"missing", record{"Status": "exited"}},
		{"null", record{"Status": "exited", "ExitCode": nil}},
	} {
		t.Run(tc.name+"/agent", func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			a.containerState = "exited"
			a.sessions = []record{{"id": 42, "status": "running", "container_id": "box", "no_push": true}}
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1.45/containers/box/logs":
					return response(204, nil), nil
				case "/v1.45/containers/box/json":
					return response(200, record{"State": tc.state}), nil
				}
				return a.docker(req)
			})
			s.supervise(t.Context(), 42, "box")
			if !slices.Equal(a.actions, []string{"failed", "containers/box"}) {
				t.Fatal(a.actions)
			}
		})
		t.Run(tc.name+"/verification", func(t *testing.T) {
			s := newAdmission(t).manager
			removed := false
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1.45/containers/create":
					return response(201, record{"Id": "helper"}), nil
				case "/v1.45/containers/helper/start", "/v1.45/containers/helper/logs":
					return response(204, nil), nil
				case "/v1.45/containers/helper/json":
					return response(200, record{"State": tc.state}), nil
				case "/v1.45/containers/helper":
					removed = req.Method == "DELETE"
					return response(204, nil), nil
				}
				t.Error(req.URL.Path)
				return response(400, nil), nil
			})
			scratch := &scratchSpace{volume: "fixture-verifier", slot: "verifier-0123456789abcdef0123456789abcdef"}
			err := s.runHelper(t.Context(), jobFiles{id: 42, mb: 128}, map[string]string{"LOGOS_SESSION_PHASE": "verify"}, "none", scratch)
			if err == nil || !removed {
				t.Fatal(err, removed)
			}
		})
	}
}
