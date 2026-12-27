package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type coldGuardsFunc func(context.Context, int64, string, string, bool) (bool, error)

func (f coldGuardsFunc) ColdAllowed(ctx context.Context, id int64, model, lane string, replace bool) (bool, error) {
	return f(ctx, id, model, lane, replace)
}

// This peer holds the command ACK independently of the runtime status. An
// accepted add_lane has not necessarily finished loading the model weights.
func coldPeer(t *testing.T, r *Registry) (context.Context, *websocket.Conn) {
	t.Helper()
	return coldPeerWithStatus(t, r, coldFixture(), "org/model")
}
func coldPeerWithStatus(t *testing.T, r *Registry, runtime map[string]any, models ...string) (context.Context, *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	t.Cleanup(cancel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err == nil {
			_ = r.Serve(ctx, c, Admission{Provider: 7, Worker: "GPU"})
		}
	}))
	t.Cleanup(server.Close)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	if err = wsjson.Write(ctx, c, map[string]any{"type": "hello", "actions": []string{"add_lane", "apply_lanes", "wake_lane"}, "capabilities_models": models}); err != nil {
		t.Fatal(err)
	}
	if err = wsjson.Write(ctx, c, map[string]any{"type": "status", "runtime": runtime}); err != nil {
		t.Fatal(err)
	}
	return ctx, c
}

func TestColdDispatchSharesFlightAndRequiresServingStatus(t *testing.T) {
	r := NewRegistry(time.Minute)
	var guards atomic.Int32
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { guards.Add(1); return true, nil })
	ctx, peer := coldPeer(t, r)
	leases := make(chan *WarmLease, 3)
	for range 3 {
		go func() { l, _ := r.AcquireWarm(ctx, []int64{7}, "org/model", 200); leases <- l }()
	}
	var cmd struct {
		Action string `json:"action"`
		ID     string `json:"cmd_id"`
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "add_lane" {
		t.Fatal(cmd, err)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-leases:
		t.Fatal("command acceptance exposed an unconfirmed lane")
	case <-time.After(15 * time.Millisecond):
	}
	r.mu.Lock()
	pending := r.sessions[7].pendingHost("other")
	r.mu.Unlock()
	if pending != 2048 {
		t.Fatalf("expected one reservation through serving confirmation, got %.0f MiB", pending)
	}
	fixture := coldFixture()
	fixture["lanes"] = []any{map[string]any{"lane_id": "planner-org_model", "model": "org/model", "runtime_state": "loaded", "num_parallel": 3}}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": fixture}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		select {
		case l := <-leases:
			if l == nil || l.Lane != "planner-org_model" {
				t.Fatal(l)
			}
			l.Release()
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if guards.Load() != 1 {
		t.Fatalf("single worker mutation examined %d times", guards.Load())
	}
}

func TestColdRejectedMutationBacksOffAndIgnoresAbandonedDemand(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.coldLoadDelay = 100 * time.Millisecond
	seen := make(chan struct{}, 3)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) {
		seen <- struct{}{}
		return false, nil
	})
	ctx, _ := coldPeer(t, r)
	request, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := r.AcquireWarm(request, []int64{7}, "org/model", 1); done <- err }()
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-seen:
		t.Fatal("retried a held lane immediately")
	case <-time.After(25 * time.Millisecond):
	}
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected cancellation")
	}
	select {
	case <-seen:
		t.Fatal("abandoned demand triggered another action")
	case <-time.After(120 * time.Millisecond):
	}
}

func TestColdWorkerRejectionDoesNotGenerateReplicas(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.coldLoadDelay = 75 * time.Millisecond
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _, _ = r.AcquireWarm(request, []int64{7}, "org/model", 1) }()
	var cmd struct {
		Action string `json:"action"`
		ID     string `json:"cmd_id"`
		Params struct {
			ID string `json:"lane_id"`
		} `json:"params"`
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	first := cmd.Params.ID
	started := time.Now()
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": false, "error": "GPU busy"}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil || time.Since(started) < 65*time.Millisecond || cmd.Params.ID != first {
		t.Fatal(cmd, err)
	}
	fixture := coldFixture()
	fixture["lanes"] = []any{map[string]any{"lane_id": first, "model": "org/model", "runtime_state": "error"}}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": fixture}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true}); err != nil {
		t.Fatal(err)
	}
	readCtx, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	if err := wsjson.Read(readCtx, peer, &cmd); err == nil {
		t.Fatal("spawned a new lane after persistent failure")
	}
}

func TestColdApplyRollbackReleasesReservation(t *testing.T) {
	t.Setenv("LOGOS_USE_ADDITIVE_LOADS", "false")
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _, _ = r.AcquireWarm(request, []int64{7}, "org/model", 1) }()
	var cmd operatorCommand
	if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "apply_lanes" {
		t.Fatal(cmd, err)
	}
	r.mu.Lock()
	changed := r.changeLocked()
	r.mu.Unlock()
	result := map[string]any{"success": false, "errors": []string{"GPU busy"}, "rolled_back": true}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": result}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		t.Fatal("rolled-back load waited for a serving lane")
	case <-changed:
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[7]; s == nil || s.cold != nil || r.coldCooldown[coldKey{7, "org/model"}].IsZero() {
		t.Fatal("rollback must release the worker and back off this model")
	}
}
