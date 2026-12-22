package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestFailedRecoveryWaitsForAnEarlierSupervisorToFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAdmission(t)
		s := a.manager
		a.sessions = []record{{"id": 42, "status": "starting", "no_push": true}, {"id": 43, "status": "starting", "no_push": true}}
		container := func(id string) containerRow {
			labels := map[string]string{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": id}
			return containerRow{ID: "box-" + id, State: "created", Labels: labels}
		}
		inspecting, finished := make(chan struct{}), make(chan struct{})
		starts := 0
		s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.Path == "/v1.45/containers/json":
				return response(200, []containerRow{container("42"), container("43")}), nil
			case strings.HasSuffix(req.URL.Path, "/start"):
				starts++
				if starts == 1 {
					return response(204, nil), nil
				}
				// Whichever row is visited first, its supervisor is already
				// inspecting the container when the next start loses contact.
				<-inspecting
				return nil, io.ErrUnexpectedEOF
			case strings.HasSuffix(req.URL.Path, "/logs"):
				return response(204, nil), nil
			case strings.HasSuffix(req.URL.Path, "/json"):
				close(inspecting)
				<-req.Context().Done()
				// Shutdown of the in-flight transport consumes virtual time.
				time.Sleep(time.Second)
				close(finished)
				return nil, req.Context().Err()
			default:
				return a.docker(req)
			}
		})
		err := s.start(t.Context())
		select {
		case <-finished:
		default:
			t.Error("installation could be handed over while supervision is still active")
		}
		s.tasks.Wait()
		if !errors.Is(err, io.ErrUnexpectedEOF) || starts != 2 || len(s.jobs) != 0 {
			t.Fatal(err, starts, s.jobs)
		}
	})
}
