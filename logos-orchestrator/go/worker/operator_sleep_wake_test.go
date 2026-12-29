package worker

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestManualDrainStepBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit, wait time.Duration
	}{
		{"default", 0, 60 * time.Second},
		{"limited", 5 * time.Second, 5 * time.Second},
		{"expired", -time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, _ := residentRegistry(t, residentFixture())
				s.life = t.Context()
				s.warm.active["main"] = 1
				ctx := t.Context()
				if tc.limit != 0 {
					bounded, cancel := context.WithDeadline(ctx, time.Now().Add(tc.limit))
					defer cancel()
					ctx = bounded
				}
				o := Operations{Registry: r, Store: &laneOpsFixture{}}
				started := time.Now()
				code, _ := o.drain(ctx, s, "main")
				if elapsed := time.Since(started); code != 409 || elapsed != tc.wait || s.residency.mutating() {
					t.Fatal(code, elapsed)
				}
			})
		})
	}
}

func TestManualWakeSessionErrors(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"offline", "No active logosnode worker session"},
		{"stale", "logosnode worker session is stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, _ := residentRegistry(t, residentFixture())
			if tc.name == "offline" {
				delete(r.sessions, 7)
			} else {
				s.Heartbeat = time.Now().Add(-2 * time.Minute)
			}
			call := operatorRequest(t.Context(), Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
			w := call("lanes/wake", `{"provider_id":7,"lane_id":"main"}`)
			var got map[string]string
			if w.Code != 503 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !maps.Equal(got, map[string]string{"error": tc.want}) {
				t.Fatal(w.Code, w.Body)
			}
		})
	}
}

func TestManualSleepWakeReplyAndDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, route string
		timeout     bool
	}{
		{"wake", "wake", false},
		{"wake timeout", "wake", true},
		{"sleep timeout", "sleep", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				if tc.route == "wake" {
					p.lane()["sleep_state"] = "sleeping"
				}
				p.report()
				call := operatorRequest(p.ctx, Operations{Registry: p.r, Store: p.store, Secret: "ops"})
				started := time.Now()
				go func() { p.done <- call("lanes/"+tc.route, `{"provider_id":7,"lane_id":"main"}`) }()
				var cmd operatorCommand
				if err := wsjson.Read(p.ctx, p.peer, &cmd); err != nil {
					t.Fatal(err)
				}
				params := map[string]any{"lane_id": "main"}
				if tc.route == "sleep" {
					params["level"], params["mode"] = 1.0, "wait"
				}
				if cmd.Action != tc.route+"_lane" || !maps.Equal(cmd.Params, params) {
					t.Fatal(cmd)
				}
				if tc.timeout {
					if tc.route == "sleep" {
						time.Sleep(120 * time.Second)
						synctest.Wait()
						if len(p.done) == 0 || !p.blocked() {
							t.Fatal("the HTTP deadline must leave the pending sleep reserved")
						}
						if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Reason: hostRAMPressure, Error: "not enough host RAM"}); err != nil {
							t.Fatal(err)
						}
						synctest.Wait()
					}
					p.check(503, "", "Command timeout waiting for worker response")
					if elapsed := time.Since(started); elapsed != 120*time.Second {
						t.Fatal(elapsed)
					}
					return
				}
				result := json.RawMessage(`{"lane_id":"main","sleep_state":"awake"}`)
				if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Success: true, Result: result}); err != nil {
					t.Fatal(err)
				}
				w := <-p.done
				var got map[string]string
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !maps.Equal(got, map[string]string{"lane_id": "main", "sleep_state": "awake"}) {
					t.Fatal(w.Code, w.Body)
				}
			})
		})
	}
}
