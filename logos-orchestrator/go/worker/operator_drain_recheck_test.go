package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestManualDrainAfterCancelledInference(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.s.canCancel = true
		lease, err := p.r.AcquireWarm(p.ctx, []int64{7}, "resident", 1)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(p.ctx)
		defer cancel()
		go func() {
			defer lease.Release()
			_, _ = lease.Infer(ctx, map[string]any{"lane_id": lease.Lane})
		}()
		var inference, abort operatorCommand
		if err = wsjson.Read(p.ctx, p.peer, &inference); err != nil || inference.Action != "infer" {
			t.Fatal(inference, err)
		}
		// The worker can report an acquisition after the client gives up and
		// the scheduler releases its lease, before the worker handles the abort.
		p.store.duringCheck = func() {
			p.lane()["active_requests"] = 1
			p.report()
		}
		p.start()
		if !p.blocked() || p.store.reads != 1 {
			t.Fatal("ignored outstanding lease")
		}
		cancel()
		synctest.Wait()
		if err = wsjson.Read(p.ctx, p.peer, &abort); err != nil || abort.Action != "cancel_command" || abort.Params["target_cmd_id"] != inference.ID {
			t.Fatal(abort, err)
		}
		if err = p.r.receive(p.s, Frame{Type: "command_result", ID: abort.ID, Success: true}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !p.blocked() || len(p.done) > 0 || len(p.s.pending) > 0 {
			t.Fatal("did not wait for the late worker activity")
		}
		time.Sleep(4 * time.Second)
		p.lane()["active_requests"] = 0
		p.report()
		p.ack(p.command("sleep_lane"))
		p.lane()["sleep_state"] = "sleeping"
		p.report()
		p.check(200, "slept", "")
		if p.store.reads != 3 {
			t.Fatal("reservations not rechecked after the wait")
		}
	})
}

func TestManualDrainActivityDuringUnloadMark(t *testing.T) {
	for _, action := range []string{"delete_lane", "apply_lanes"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.r.coldApply = action == "apply_lanes"
				p.s.actions["apply_lanes"] = true
				p.lane()["sleep_state"] = "unsupported"
				p.store.duringMark = func() {
					p.lane()["backend_metrics"] = map[string]any{"queue_waiting": 1}
					p.report()
				}
				p.start()
				if !p.blocked() || len(p.done) > 0 || len(p.s.pending) > 0 {
					t.Fatal("must wait without sending the unload")
				}
				time.Sleep(4 * time.Second)
				p.lane()["backend_metrics"] = map[string]any{"requests_running": 1}
				p.report()
				synctest.Wait()
				if !p.blocked() || len(p.s.pending) > 0 {
					t.Fatal("engine still busy")
				}
				delete(p.lane(), "backend_metrics")
				p.report()
				var msg operatorCommand
				if err := wsjson.Read(p.ctx, p.peer, &msg); err != nil || msg.Action != action {
					t.Fatal(msg, err)
				}
				p.ack(msg)
				p.data["lanes"] = []any{}
				p.report()
				p.check(200, "unloaded", "does not support sleep")
				if len(p.store.events) != 3 {
					t.Fatal("wrong number of restore mutations")
				}
				start, undo, sent := <-p.store.events, <-p.store.events, <-p.store.events
				if !start.add || undo.add || !sent.add || start.stamp != undo.stamp || start.stamp == sent.stamp {
					t.Fatal(start, undo, sent)
				}
			})
		})
	}
}

func drainWithLateActivity(t *testing.T, initial time.Duration) *drainProbe {
	t.Helper()
	p := newDrainProbe(t)
	if initial > 0 {
		p.lane()["active_requests"] = 1
	}
	p.store.duringCheck = func() { p.lane()["active_requests"] = 2; p.report() }
	p.start()
	if initial > 0 {
		time.Sleep(initial)
		p.lane()["active_requests"] = 0
		p.report()
		synctest.Wait()
	}
	if !p.blocked() || len(p.done) > 0 || len(p.s.pending) > 0 {
		t.Fatal("no wait before terminal command")
	}
	return p
}

func TestManualDrainRecheckDeadline(t *testing.T) {
	for _, initial := range []time.Duration{0, 58 * time.Second} {
		t.Run(initial.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := drainWithLateActivity(t, initial)
				start := time.Now()
				p.check(502, "", "still serving")
				if time.Since(start) != min(60*time.Second, 115*time.Second-initial) {
					t.Fatal("terminal wait", time.Since(start))
				}
			})
		})
	}
}

func TestManualDrainRecheckStatus(t *testing.T) {
	for _, name := range []string{"removed", "already asleep", "new pressure"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := drainWithLateActivity(t, 0)
				p.lane()["active_requests"] = 0
				switch name {
				case "already asleep":
					p.lane()["sleep_state"] = "sleeping"
					p.report()
					p.check(200, "slept", "")
				case "removed":
					p.data["lanes"] = []any{}
					p.report()
					p.check(200, "unloaded", "removed")
				case "new pressure":
					p.data["host_memory"].(map[string]any)["available_mb"] = 2000
					p.report()
					p.ack(p.command("delete_lane"))
					p.data["lanes"] = []any{}
					p.report()
					p.check(200, "unloaded", "escalated")
				}
			})
		})
	}
}

func TestManualDrainRecheckGuards(t *testing.T) {
	for _, name := range []string{"reservation", "journal", "replacement", "name reused", "restarted", "transition", "second burst"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := drainWithLateActivity(t, 0)
				p.lane()["active_requests"] = 0
				switch name {
				case "reservation":
					p.store.holds = []LaneHold{{Model: "resident", ModelScoped: true}}
				case "journal":
					p.r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "resident"})
				case "replacement":
					p.lane()["model"] = "replacement"
				case "transition":
					p.lane()["transition"] = "stopping"
				case "name reused", "restarted", "second burst":
					p.lane()["sleep_state"] = "unsupported"
					p.store.duringMark = func() {
						lanes := p.data["lanes"]
						switch name {
						case "name reused":
							p.data["lanes"] = []any{}
						case "restarted":
							p.lane()["runtime_state"] = "starting"
						case "second burst":
							p.lane()["active_requests"] = 1
						}
						p.report()
						p.data["lanes"] = lanes
						p.lane()["runtime_state"] = "loaded"
						p.report()
					}
				}
				p.report()
				synctest.Wait()
				if len(p.done) == 0 {
					t.Fatal("retried a changed or ineligible lane")
				}
				p.check(502, "", "")
			})
		})
	}
}
