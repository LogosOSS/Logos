package worker

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestWaitingRequestSendsWidestFittingWindow(t *testing.T) {
	const model = "org/model"
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	f := contextFloorFixture(19500)
	ctx, peer := coldPeerWithStatus(t, r, f, model)
	leases := make(chan *WarmLease, 1)
	go func() {
		lease, err := r.AcquireWarm(ctx, []int64{7}, model, 200)
		if err != nil {
			t.Errorf("acquire warm lease: %v", err)
		}
		leases <- lease
	}()
	var cmd struct {
		ID     string `json:"cmd_id"`
		Action string `json:"action"`
		Params struct {
			Lane   string `json:"lane_id"`
			Config struct {
				KV     string `json:"kv_cache_memory_bytes"`
				Window int    `json:"max_model_len"`
			} `json:"vllm_config"`
		} `json:"params"`
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.Action != "add_lane" || cmd.Params.Config.Window != 66000 || cmd.Params.Config.KV != "2G" {
		t.Fatalf("unexpected load %+v", cmd)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true}); err != nil {
		t.Fatal(err)
	}
	f["lanes"] = []any{map[string]any{"lane_id": cmd.Params.Lane, "model": model, "runtime_state": "loaded", "num_parallel": 1}}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": f}); err != nil {
		t.Fatal(err)
	}
	select {
	case l := <-leases:
		if l == nil || l.Lane != cmd.Params.Lane {
			t.Fatal(l)
		}
		l.Release()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestQueuedLoadReclaimsOnlyWhenNoPeerHasRoom(t *testing.T) {
	const model = "org/model"
	f := residentFixture()
	setContextFloor(f)
	r, a, b, now := queuedPeers(t, "demand", f, contextFloorFixture(19500))
	if estimate, ok := r.ReadinessFor(a.Provider, model); !ok || estimate.Tier != "cold_reclaim" {
		t.Fatalf("unexpected estimate %+v, %v", estimate, ok)
	}
	w := &warmWaiter{ctx: t.Context(), providers: []int64{a.Provider, b.Provider}}
	r.enqueueWarm(model, w)
	if got := r.reclaim(a, model, now, false); got != nil {
		t.Fatal("eviction despite room on peer")
	}
	w.providers = []int64{a.Provider}
	if got := r.reclaim(a, model, now, false); got == nil || got.command != "sleep_lane" {
		t.Fatal("missing reclaim for queued request")
	}
}
