package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type drainStore struct {
	*laneOpsFixture
	reads       int
	duringCheck func()
	duringMark  func()
	holds       []LaneHold
}

func (d *drainStore) LaneHolds(context.Context, int64) ([]LaneHold, error) {
	d.reads++
	if d.reads == 2 && d.duringCheck != nil {
		d.duringCheck()
	}
	return d.holds, nil
}

func (d *drainStore) MarkUnload(ctx context.Context, id int64, lane string, stamp float64, add bool) error {
	if add && d.duringMark != nil {
		d.duringMark()
		d.duringMark = nil
	}
	return d.laneOpsFixture.MarkUnload(ctx, id, lane, stamp, add)
}

type drainProbe struct {
	t     *testing.T
	r     *Registry
	s     *session
	store *drainStore
	ctx   context.Context
	peer  *websocket.Conn
	data  map[string]any
	done  chan *httptest.ResponseRecorder
}

func newDrainProbe(t *testing.T) *drainProbe {
	t.Helper()
	f := residentFixture()
	f["lanes"].([]any)[0].(map[string]any)["host_ram_mb"] = 5000
	p := f["model_profiles"].(map[string]any)["resident"].(map[string]any)
	p["host_ram_residual_mb"], p["sleep_l1_transient_host_ram_mb"] = 40000, 2000
	r, s, _ := residentRegistry(t, f)
	r.warmQueue = nil
	r.coldApply = false
	ctx, cancel := context.WithTimeout(t.Context(), 130*time.Second)
	t.Cleanup(cancel)
	s.life = ctx
	s.pending = make(map[string]pendingCommand)
	s.writing = make(chan struct{}, 1)
	h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
	peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.CloseNow(); s.conn.CloseNow() })
	store := &drainStore{laneOpsFixture: &laneOpsFixture{events: make(chan unloadEvent, 4)}}
	return &drainProbe{t: t, r: r, s: s, store: store, ctx: ctx, peer: peer, data: f, done: make(chan *httptest.ResponseRecorder, 1)}
}

func (p *drainProbe) blocked() bool {
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	return p.s.residency.blocked("main")
}

func (p *drainProbe) lane() map[string]any { return p.data["lanes"].([]any)[0].(map[string]any) }

func (p *drainProbe) report() {
	p.t.Helper()
	if err := p.r.receive(p.s, Frame{Type: "status", Runtime: coldRuntime(p.t, p.data)}); err != nil {
		p.t.Fatal(err)
	}
}

func (p *drainProbe) start() {
	p.t.Helper()
	p.report()
	call := operatorRequest(p.ctx, Operations{Registry: p.r, Store: p.store, Secret: "ops"})
	go func() { p.done <- call("lanes/drain", `{"provider_id":7,"lane_id":"main"}`) }()
	synctest.Wait()
}

func (p *drainProbe) command(want string) operatorCommand {
	p.t.Helper()
	synctest.Wait()
	select {
	case w := <-p.done:
		p.t.Fatalf("expected %s, got HTTP %d: %s", want, w.Code, w.Body)
	default:
	}
	var msg operatorCommand
	if err := wsjson.Read(p.ctx, p.peer, &msg); err != nil || msg.Action != want || msg.Params["lane_id"] != "main" || want == "sleep_lane" && msg.Params["level"] != 1.0 {
		p.t.Fatalf("want %s, got %+v: %v", want, msg, err)
	}
	if !p.blocked() {
		p.t.Fatal("lane reopened before command")
	}
	return msg
}

func (p *drainProbe) ack(msg operatorCommand) {
	p.t.Helper()
	if err := p.r.receive(p.s, Frame{Type: "command_result", ID: msg.ID, Success: true}); err != nil {
		p.t.Fatal(err)
	}
	synctest.Wait()
	if !p.blocked() || len(p.done) > 0 {
		p.t.Fatal("acknowledgement mistaken for final status")
	}
}

func (p *drainProbe) check(code int, status, reason string) {
	p.t.Helper()
	w := <-p.done
	var body map[string]string
	if w.Code != code || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["status"] != status || code == 200 && body["lane_id"] != "main" || !strings.Contains(body["reason"]+body["error"], reason) {
		p.t.Fatalf("want %d %q %q, got %d %s", code, status, reason, w.Code, w.Body)
	}
	p.r.mu.Lock()
	defer p.r.mu.Unlock()
	if p.s.residency.mutating() || p.s.residency.blocked("main") || len(p.s.pending) > 0 {
		p.t.Fatal("terminal step leaked a command or kept the cold mark")
	}
}

func TestManualDrainTerminalDecision(t *testing.T) {
	for _, tc := range []struct {
		name, state          string
		available            any
		fresh                int
		want, status, reason string
	}{
		{"ample", "awake", 44096, 0, "sleep_lane", "slept", ""},
		{"low", "awake", 30000, 0, "delete_lane", "unloaded", "30000MB available < 44096MB required"},
		{"full residual", "awake", 44095, 0, "delete_lane", "unloaded", "44095MB available < 44096MB required"},
		{"unsupported", "unsupported", 0, 0, "delete_lane", "unloaded", "does not support sleep mode"},
		{"normalized unsupported", " UnSupported ", 50000, 0, "delete_lane", "unloaded", "does not support sleep mode"},
		{"unknown memory", "awake", nil, 0, "sleep_lane", "slept", ""},
		{"worker removed during sleep", "awake", 50000, 0, "sleep_lane", "unloaded", "escalated"},
		{"fresh incremental boundary", "awake", 50000, 39096, "sleep_lane", "slept", ""},
		{"fresh pressure", "awake", 50000, 39095, "delete_lane", "unloaded", "escalated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.lane()["sleep_state"] = tc.state
				host := p.data["host_memory"].(map[string]any)
				host["available_mb"] = tc.available
				if tc.fresh > 0 {
					p.store.duringCheck = func() { host["available_mb"] = tc.fresh; p.report() }
				}
				p.start()
				msg := p.command(tc.want)
				p.ack(msg)
				if tc.status == "unloaded" {
					p.data["lanes"] = []any{}
				} else {
					p.lane()["sleep_state"] = "sleeping"
				}
				p.report()
				p.check(200, tc.status, tc.reason)
				if tc.want == "delete_lane" {
					if len(p.store.events) != 1 || !(<-p.store.events).add {
						t.Fatal("missing or duplicate unload attempt")
					}
				} else if len(p.store.events) != 0 {
					t.Fatal("unexpected unload attempt")
				}
			})
		})
	}
}

func TestManualDrainDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lock, busy time.Duration
	}{
		{"strict wait", 0, 60 * time.Second},
		{"timeout after lock", 105 * time.Second, 10 * time.Second},
		{"lock delays strict wait", 25 * time.Second, 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.lane()["active_requests"] = 3
				if tc.lock > 0 {
					p.s.residency.action = &residencyAction{lane: "main"}
				}
				p.start()
				if tc.lock > 0 {
					time.Sleep(tc.lock)
					p.r.mu.Lock()
					p.s.residency.action = nil
					p.r.wakeScheduler()
					p.r.mu.Unlock()
					synctest.Wait()
				}
				if !p.blocked() {
					t.Fatal("busy lane did not start a strict wait after acquiring the lock")
				}
				started := time.Now()
				p.check(409, "", "60s")
				if time.Since(started) != tc.busy || p.store.reads != 1 || len(p.store.events) > 0 {
					t.Fatal("unexpected budget or command", time.Since(started))
				}
			})
		})
	}
}

func TestManualDrainTerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		name           string
		code           int
		status, reason string
	}{
		{"removed", 200, "unloaded", "the lane was removed while the drain was in flight"},
		{"disconnect", 502, "", "disconnected"},
		{"awake", 502, "", "still awake and serving"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.lane()["active_requests"] = 1
				p.start()
				time.Sleep(10 * time.Second)
				p.lane()["active_requests"] = 0
				switch tc.name {
				case "removed":
					p.data["lanes"] = []any{}
					p.report()
				case "disconnect":
					p.r.mu.Lock()
					delete(p.r.sessions, 7)
					p.r.wakeScheduler()
					p.r.mu.Unlock()
				case "awake":
					p.report()
					p.ack(p.command("sleep_lane"))
					p.report()
				}
				p.check(tc.code, tc.status, tc.reason)
				if tc.name != "awake" && p.store.reads != 1 {
					t.Fatal("attempted terminal step without a lane")
				}
			})
		})
	}
}

func TestManualDrainTerminalBudget(t *testing.T) {
	for _, tc := range []struct {
		name          string
		lock, confirm time.Duration
	}{
		{"normal", 0, 30 * time.Second},
		{"shared limit", 105 * time.Second, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				if tc.lock > 0 {
					p.s.residency.action = &residencyAction{lane: "main"}
				}
				p.start()
				if tc.lock > 0 {
					time.Sleep(tc.lock)
					p.report()
					p.r.mu.Lock()
					p.s.residency.action = nil
					p.r.wakeScheduler()
					p.r.mu.Unlock()
				}
				p.ack(p.command("sleep_lane"))
				p.report()
				started := time.Now()
				p.check(502, "", "still awake and serving")
				if time.Since(started) != tc.confirm {
					t.Fatal("confirmation budget", time.Since(started))
				}
			})
		})
	}
}

func TestManualDrainGuards(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*Registry, *session)
		secret  string
		code    int
		message string
	}{
		{"disabled", nil, "", 403, ""},
		{"unauthorized", nil, "different", 401, ""},
		{"offline", func(r *Registry, _ *session) { delete(r.sessions, 7) }, "ops", 503, "Worker not connected"},
		{"before status", func(_ *Registry, s *session) { s.HasStatus = false }, "ops", 503, "first status"},
		{"missing", func(_ *Registry, s *session) { s.residency.rows = nil }, "ops", 404, "not found"},
		{"no planner", func(r *Registry, _ *session) { r.ColdGuards = nil }, "ops", 503, "Capacity planner not ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, s, _ := residentRegistry(t, residentFixture())
			if tc.setup != nil {
				tc.setup(r, s)
			}
			store := &drainStore{laneOpsFixture: &laneOpsFixture{}}
			call := operatorRequest(t.Context(), Operations{Registry: r, Store: store, Secret: tc.secret})
			w := call("lanes/drain", `{"provider_id":7,"lane_id":"main"}`)
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.message) || s.residency.mutating() || store.reads > 1 {
				t.Fatal(w.Code, w.Body)
			}
			if tc.name == "no planner" {
				return
			}
			for _, route := range []string{"lanes/sleep", "lanes/wake"} {
				if route == "lanes/wake" && (tc.name == "missing" || tc.name == "before status") {
					continue
				}
				want := tc.message
				if route == "lanes/wake" && tc.name == "offline" {
					want = "No active logosnode worker session"
				}
				if w := call(route, `{"provider_id":7,"lane_id":"main"}`); w.Code != tc.code || !strings.Contains(w.Body.String(), want) {
					t.Fatal(route, w.Code, w.Body)
				}
			}
		})
	}
}

func TestManualDrainRechecksBeforeDispatch(t *testing.T) {
	for _, name := range []string{"reservation", "active", "new model", "disconnect"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.store.duringCheck = func() {
					p.data["host_memory"].(map[string]any)["available_mb"] = 2000
					switch name {
					case "reservation":
						p.r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "resident"})
					case "active":
						p.lane()["active_requests"] = 1
					case "new model":
						p.lane()["model"] = "replacement"
					case "disconnect":
						p.r.mu.Lock()
						delete(p.r.sessions, 7)
						p.r.wakeScheduler()
						p.r.mu.Unlock()
						return
					}
					p.report()
				}
				p.start()
				p.check(502, "", "")
				if len(p.store.events) != 0 {
					t.Fatal("stale sleep escalated to unload")
				}
			})
		})
	}
}

func TestManualDrainLateRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.data["host_memory"].(map[string]any)["available_mb"] = 2000
		p.start()
		cmd := p.command("delete_lane")
		stamp := <-p.store.events
		if !stamp.add {
			t.Fatal(stamp)
		}
		started := time.Now()
		w := <-p.done
		if w.Code != 502 || time.Since(started) != 30*time.Second || p.blocked() || len(p.store.events) > 0 {
			t.Fatal("incorrect timeout or premature restore", w.Code, time.Since(started))
		}
		if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Success: false, Error: "worker refused command"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(p.store.events) != 1 {
			t.Fatal("refusal did not settle the restore record")
		}
		if settled := <-p.store.events; settled.add || settled.stamp != stamp.stamp {
			t.Fatal(stamp, settled)
		}
	})
}

func TestManualSleepIsIndependentOfDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.data["host_memory"].(map[string]any)["available_mb"] = 2000
		p.lane()["active_requests"] = 2
		p.report()
		call := operatorRequest(p.ctx, Operations{Registry: p.r, Store: p.store, Secret: "ops"})
		sleep := func() { p.done <- call("lanes/sleep", `{"provider_id":7,"lane_id":"main"}`) }
		go sleep()
		if w := <-p.done; w.Code != 409 || !strings.Contains(w.Body.String(), "host RAM") || len(p.store.events) != 0 || p.blocked() {
			t.Fatal("unsafe sleep should leave the lane running", w.Code, w.Body)
		}
		p.data["host_memory"].(map[string]any)["available_mb"] = 39096
		p.report()
		go sleep()
		var cmd operatorCommand
		if err := wsjson.Read(p.ctx, p.peer, &cmd); err != nil || cmd.Action != "sleep_lane" || cmd.Params["level"] != 1.0 || cmd.Params["mode"] != "wait" || cmd.Params["lane_id"] != "main" {
			t.Fatal(cmd, err)
		}
		go sleep()
		if w := <-p.done; w.Code != 409 || !p.blocked() {
			t.Fatal("allowed concurrent sleep", w.Code, w.Body)
		}
		if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Success: true, Result: json.RawMessage(`{"lane_id":"main"}`)}); err != nil {
			t.Fatal(err)
		}
		if w := <-p.done; w.Code != 200 || !strings.Contains(w.Body.String(), `"lane_id":"main"`) {
			t.Fatal(w.Code, w.Body)
		}
		if !p.blocked() {
			t.Fatal("released the reservation before a fresh status")
		}
		p.lane()["sleep_state"] = " Unsupported "
		p.report()
		synctest.Wait()
		if p.blocked() {
			t.Fatal("sleep reservation leaked")
		}
		go sleep()
		if w := <-p.done; w.Code != 409 || !strings.Contains(w.Body.String(), "enable_sleep_mode") || len(p.store.events) != 0 {
			t.Fatal(w.Code, w.Body)
		}
	})
}

func TestManualDrainRechecksFailureDoesNotUnload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.start()
		cmd := p.command("sleep_lane")
		p.data["host_memory"].(map[string]any)["available_mb"] = 1000
		p.report()
		if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Success: false, Error: "worker refused 'sleep_lane'"}); err != nil {
			t.Fatal(err)
		}
		p.check(502, "", "worker refused 'sleep_lane'")
		if len(p.store.events) != 0 {
			t.Fatal("attempted to unload following a refusal")
		}
	})
}
