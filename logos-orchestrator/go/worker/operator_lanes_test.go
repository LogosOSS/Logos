package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

type unloadEvent struct {
	stamp float64
	add   bool
}
type laneOpsFixture struct {
	operatorFixture
	events chan unloadEvent
}

func (s *laneOpsFixture) LaneHolds(context.Context, int64) ([]LaneHold, error) { return nil, nil }
func (s *laneOpsFixture) MarkUnload(_ context.Context, _ int64, _ string, n float64, add bool) error {
	s.events <- unloadEvent{n, add}
	return nil
}

func TestTimedOutOperatorUnloadSettlesOnlyItsLateRefusal(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	store := &laneOpsFixture{events: make(chan unloadEvent, 4)}
	o := Operations{Registry: r, Store: store}
	var s *session
	for s == nil && ctx.Err() == nil {
		s, _ = o.opSession(7)
		if s == nil {
			time.Sleep(time.Millisecond)
		}
	}
	if s == nil {
		t.Fatal(ctx.Err())
	}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := o.unload(request, s, "main", nil); done <- e }()
	var cmd struct {
		Action string
		ID     string `json:"cmd_id"`
	}
	if e := wsjson.Read(ctx, peer, &cmd); e != nil || cmd.Action != "delete_lane" {
		t.Fatal(cmd, e)
	}
	mark := <-store.events
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	select {
	case e := <-store.events:
		t.Fatalf("uncertain outcome cleared: %+v", e)
	default:
	}
	if e := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"ok": false, "error": "lane is calibrating"}}); e != nil {
		t.Fatal(e)
	}
	select {
	case settled := <-store.events:
		if !mark.add || settled.add || mark.stamp != settled.stamp {
			t.Fatal(mark, settled)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestManualDrainWaitsForRuntimeAndReopensAfterTimeout(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	f := residentFixture()
	send := func(value any) {
		t.Helper()
		if e := wsjson.Write(ctx, peer, value); e != nil {
			t.Fatal(e)
		}
	}
	send(map[string]any{"type": "status", "runtime": f})
	o := Operations{Registry: r, Store: &laneOpsFixture{events: make(chan unloadEvent, 4)}}
	var s *session
	for ctx.Err() == nil {
		r.mu.Lock()
		s = r.sessions[7]
		ready := s != nil && len(s.residency.rows) == 1
		if ready {
			s.warm.active["main"] = 1
		}
		r.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if s == nil {
		t.Fatal(ctx.Err())
	}
	request, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	code, _ := o.drain(request, s, "main")
	cancel()
	if code != 409 {
		t.Fatalf("busy lane returned %d", code)
	}
	r.mu.Lock()
	if s.residency.blocked("main") {
		t.Fatal("timed-out drain left lane blocked")
	}
	s.warm.active["main"] = 0
	r.mu.Unlock()
	done := make(chan int, 1)
	go func() { code, _ := o.drain(ctx, s, "main"); done <- code }()
	var cmd struct {
		Action string
		ID     string `json:"cmd_id"`
	}
	if e := wsjson.Read(ctx, peer, &cmd); e != nil || cmd.Action != "sleep_lane" {
		t.Fatal(cmd, e)
	}
	send(map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true})
	select {
	case code := <-done:
		t.Fatalf("drain complete at command ACK: %d", code)
	case <-time.After(15 * time.Millisecond):
	}
	l := f["lanes"].([]any)[0].(map[string]any)
	l["runtime_state"], l["sleep_state"] = "sleeping", "sleeping"
	send(map[string]any{"type": "status", "runtime": f})
	select {
	case code := <-done:
		if code != 200 {
			t.Fatal(code)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
