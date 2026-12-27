package worker

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func twoPinnedLanes() *lockSnapshot {
	locks := &lockSnapshot{revisions: make(map[string]lockRevision)}
	for _, gpu := range []string{"1", "2"} {
		id := "pinned-" + gpu
		cfg := map[string]any{"lane_id": id, "model": "fixture/locked-" + gpu, "gpu_devices": gpu}
		locks.held = append(locks.held, restoreLock{id, 1, map[string]map[string]any{id: {"lane_config": cfg}}})
		locks.revisions[id] = lockRevision{1, true}
	}
	return locks
}

type reconnectLocks struct {
	wantedRestore
	reads chan chan struct{}
}

func (f reconnectLocks) captureLocked(ctx context.Context, _ int64, lanes []coldLane, retry map[string]time.Time) (*restoreWork, *lockSnapshot, error) {
	release := make(chan struct{})
	select {
	case f.reads <- release:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	select {
	case <-release:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	state := twoPinnedLanes()
	return prepareLocked(state.held, lanes, nil, retry, time.Now()), state, nil
}

func (f reconnectLocks) restoreStillHeld(context.Context, int64, *restoreWork) (bool, error) {
	return true, nil
}

func TestReconnectReservesBothLockedGPUsBeforeQueuedDemand(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.planner.cycle = time.Hour
	store := reconnectLocks{reads: make(chan chan struct{})}
	// The requested model has a different lane ID and passes its own lock check.
	store.coldGuardsFunc = func(context.Context, int64, string, string, bool) (bool, error) { return true, nil }
	r.ColdGuards = store
	ctx, peer := coldPeer(t, r)
	f := coldFixture()
	var live []any
	for _, gpu := range []string{"1", "2"} {
		var release chan struct{}
		select {
		case release = <-store.reads:
		case <-ctx.Done():
			t.Fatal("missing lock read before restoring GPU", gpu)
		}
		r.mu.Lock()
		s := r.sessions[7]
		r.startColdLocked("org/model", &warmWaiter{ctx: ctx, providers: []int64{7}})
		conflict := s.cold != nil || manualPlan(s, "org/model", 0) != nil
		r.mu.Unlock()
		close(release)
		if conflict {
			t.Fatal("normal load claimed GPUs while a locked copy was missing")
		}
		var cmd struct {
			Action string
			ID     string `json:"cmd_id"`
			Params map[string]any
		}
		if err := wsjson.Read(ctx, peer, &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd.Action != "add_lane" || cmd.Params["lane_id"] != "pinned-"+gpu || cmd.Params["gpu_devices"] != gpu {
			t.Fatalf("expected locked lane on GPU %s first, got %+v", gpu, cmd)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "success": true, "cmd_id": cmd.ID}); err != nil {
			t.Fatal(err)
		}
		live = append(live, map[string]any{"model": cmd.Params["model"], "lane_id": cmd.Params["lane_id"], "gpu_devices": gpu, "lane_config": cmd.Params, "runtime_state": "loaded"})
		f["lanes"] = live
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": f}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestoreReservationsRespectCooldownUnloadAndUnlock(t *testing.T) {
	f := coldFixture()
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, f)}}
	locks := twoPinnedLanes()
	now := time.Now()
	retry := map[string]time.Time{"pinned-1": now.Add(time.Minute), "pinned-2": now.Add(time.Minute)}
	if job := prepareLocked(locks.held, nil, nil, retry, now); job != nil {
		t.Fatal("ignored retry cooldown")
	}
	s.acceptRestoreSnapshot(locks)
	if s.requestPlan("org/model") != nil {
		t.Fatal("spent a locked GPU during a failed start's cooldown")
	}
	// Only GPU 1 is released. The worker can use a separate pair of GPUs.
	s.mergeLock("pinned-1", lockRevision{2, false})
	s.acceptRestoreSnapshot(locks)
	if s.requestPlan("org/model") != nil {
		t.Fatal("spent GPU 2 after releasing only GPU 1")
	}
	f["devices"].(map[string]any)["devices"].([]any)[0].(map[string]any)["memory_free_mb"] = 23000
	s.Runtime = coldRuntime(t, f)
	s.statuses++
	if p := s.requestPlan("org/model"); p == nil || p.params["gpu_devices"] != "0,1" {
		t.Fatalf("unrelated GPUs were blocked: %+v", p)
	}
	locks.held[1].record["pinned-2"]["unloading"] = float64(1)
	s.acceptRestoreSnapshot(locks)
	if p := s.requestPlan("org/model"); p == nil || p.params["gpu_devices"] != "0,2" {
		t.Fatalf("intentional unload kept reserving GPU 2: %+v", p)
	}
}

func TestRestoreReservesLaneNameSlotAndHostBeforePlacement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		limit, available int
		allow            bool
	}{
		{"last slot", 1, 8192, false},
		{"last host memory", 2, 8191, false},
		{"independent copy", 2, 8192, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := parallelLoadFixture()
			f["max_lanes"] = tc.limit
			f["host_memory"].(map[string]any)["available_mb"] = hostMarginMB + tc.available
			_, s, _ := residentRegistry(t, f)
			pins := map[string]restorePin{"planner-resident": {model: "resident", gpus: []int{0}}}
			s.restorePins = map[string]map[string]restorePin{"*": pins, "planner-resident": pins}
			for _, plan := range []*coldProposal{s.requestPlan("resident"), manualPlan(s, "resident", 0)} {
				if (plan != nil) != tc.allow {
					t.Fatalf("unexpected placement: %+v", plan)
				}
				if plan != nil && (plan.lane != "planner-resident-2" || plan.params["gpu_devices"] != "1") {
					t.Fatalf("placement used the missing lane's name or GPU: %+v", plan)
				}
			}
		})
	}
}
