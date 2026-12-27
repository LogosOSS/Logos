package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestProjectCommandTimeoutIsTerminalAndReportable(t *testing.T) {
	for _, step := range []struct{ phase, kind, command string }{{"pulling", "pull_failed", "pull"}, {"swapping", "swap_failed", "up"}} {
		t.Run(step.phase, func(t *testing.T) {
			root := fakeDocker(t, `exec sleep 8`)
			t.Setenv("NODE_MANAGER_KIND", "core")
			t.Setenv("NODE_MANAGER_DEPLOYER_KEY", "test")
			t.Setenv("NODE_MANAGER_LOGOS_URL", "https://control.invalid")
			t.Setenv("NODE_MANAGER_PULL_TIMEOUT_S", "0.2")
			t.Setenv("NODE_MANAGER_SWAP_TIMEOUT_S", "0.2")
			c := workerOrder("step", "release")
			c.Record["phase"], c.Record["compose_settled"], c.Record["from_logos"] = step.phase, true, true
			e := configuredEngine(false)
			if err := e.deployPhase(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			r, err := loadRecord(c.directory, "step")
			if err != nil {
				t.Fatal(err)
			}
			view := snapshot(r)

			if view["phase"] != "done" || view["outcome"] != "failed" || view["failure"] != step.kind || view["finished_at"] == nil || r["reported_at"] != nil {
				t.Fatal(view)
			}
			if !strings.Contains(readTrace(t, root), " "+step.command) {
				t.Fatal("missing compose command")
			}
			// The acknowledgement of the first status report is lost. A restarted
			// manager must redeliver the terminal phase without replaying Compose.
			attempts := 0
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				var body struct {
					Kind        string
					Deployments []Record
				}
				if json.NewDecoder(req.Body).Decode(&body) != nil || body.Kind != "core" || len(body.Deployments) != 1 {
					t.Fatal("missing deployment report")
				}
				status := body.Deployments[0]
				if status["phase"] != "done" || status["outcome"] != "failed" || status["failure"] != step.kind || status["message"] != view["message"] {
					t.Fatal(status)
				}
				attempts++
				if attempts == 1 {
					return nil, context.DeadlineExceeded
				}
				return reportReply(200, `{"acked":["step"]}`)
			})
			l := newLogosLink(e)
			if l.report(t.Context()) == nil || linkRecord(t, l, "step")["reported_at"] != nil {
				t.Fatal("acknowledged timed-out report")
			}
			if err := newLogosLink(e).report(t.Context()); err != nil || linkRecord(t, l, "step")["reported_at"] == nil || attempts != 2 {
				t.Fatal(err, attempts)
			}
			if strings.Count(readTrace(t, root), " "+step.command) != 1 {
				t.Fatal("replayed Compose after delivery failure")
			}
		})
	}
}
