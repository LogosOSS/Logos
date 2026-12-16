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

func TestPeriodicPlannerReclaimsThenWaitsForPublishedCapacity(t *testing.T) {
	t.Setenv("LOGOS_LANE_MIN_TENURE_S", "0.001")
	t.Setenv("LOGOS_CAPACITY_CYCLE_S", "0.01")
	r := NewRegistry(time.Minute)
	var allow atomic.Bool
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return allow.Load(), nil })
	r.coldWakeDelay = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		c, e := websocket.Accept(w, q, nil)
		if e == nil {
			_ = r.Serve(ctx, c, Admission{Provider: 7, Worker: "peer"})
		}
	}))
	defer server.Close()
	c, _, e := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer c.CloseNow()
	send := func(data any) {
		t.Helper()
		if e := wsjson.Write(ctx, c, data); e != nil {
			t.Fatal(e)
		}
	}
	type command struct {
		Action string `json:"action"`
		ID     string `json:"cmd_id"`
	}
	read := func(want string) command {
		t.Helper()
		var x command
		if e := wsjson.Read(ctx, c, &x); e != nil || x.Action != want {
			t.Fatalf("want %s got %+v %v", want, x, e)
		}
		return x
	}
	ack := func(x command) { send(map[string]any{"type": "command_result", "cmd_id": x.ID, "success": true}) }
	f := residentFixture()
	send(map[string]any{"type": "hello", "actions": []string{"sleep_lane", "add_lane"}, "capabilities_models": []string{"org/model", "resident"}})
	send(map[string]any{"type": "status", "runtime": f})
	lease := make(chan *WarmLease, 1)
	go func() { x, _ := r.AcquireWarm(ctx, []int64{7}, "org/model", 1); lease <- x }()
	time.Sleep(40 * time.Millisecond)
	r.mu.Lock()
	s := r.sessions[7]
	locked := s != nil && s.residency.blocked("main")
	r.mu.Unlock()
	if locked {
		t.Fatal("database-locked lane blocked new work")
	}
	allow.Store(true)
	first := read("sleep_lane")
	ack(first)
	select {
	case <-lease:
		t.Fatal("routed before reclaim and load completed")
	case <-time.After(22 * time.Millisecond):
	}
	l := f["lanes"].([]any)[0].(map[string]any)
	l["sleep_state"] = "sleeping"
	l["runtime_state"] = "sleeping"
	l["effective_vram_mb"] = 1000
	d := f["devices"].(map[string]any)
	d["free_memory_mb"] = 22000
	d["devices"].([]any)[0].(map[string]any)["memory_free_mb"] = 22000
	send(map[string]any{"type": "status", "runtime": f})
	next := read("add_lane")
	ack(next)
	f["lanes"] = append(f["lanes"].([]any), map[string]any{"model": "org/model", "lane_id": "planner-org_model", "runtime_state": "loaded", "gpu_devices": "0"})
	send(map[string]any{"type": "status", "runtime": f})
	select {
	case x := <-lease:
		if x == nil || x.Lane != "planner-org_model" {
			t.Fatal(x)
		}
		x.Release()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
