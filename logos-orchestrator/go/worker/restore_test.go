package worker

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestLockedWorkerRecordsSleepingLanesBeforeRestoringOverlappingAwakeLanes(t *testing.T) {
	entry := func(model, gpu string, sleeping bool) map[string]any {
		return map[string]any{"lane_config": map[string]any{"model": model, "gpu_devices": gpu}, "sleeping": sleeping}
	}
	locks := []restoreLock{{"*", 6, map[string]map[string]any{"awake": entry("alpha", "0", false), "sleeper": entry("beta", "0", true), "other": entry("gamma", "1", false)}}}
	some := func(id, model, state string) coldLane {
		return coldLane{laneTelemetry: laneTelemetry{ID: id, Model: model, State: state}, Config: map[string]any{"model": model, "gpu_devices": "0"}}
	}
	now := time.Now()
	work := prepareLocked(locks, nil, nil, nil, now)
	if work == nil || work.id != "sleeper" || work.command != "add_lane" || locks[0].record["sleeper"]["resleep"] != true {
		t.Fatal(work, locks)
	}
	s := some("sleeper", "beta", "starting")
	work = prepareLocked(locks, []coldLane{s}, nil, nil, now)
	if work == nil || work.id != "other" {
		t.Fatal(work, locks)
	}
	s.State = "loaded"
	work = prepareLocked(locks, []coldLane{s}, nil, nil, now)
	if work == nil || work.command != "sleep_lane" || work.id != "sleeper" {
		t.Fatal(work, locks)
	}
	s.Sleep = "sleeping"
	work = prepareLocked(locks, []coldLane{s}, nil, nil, now)
	if work == nil || work.id != "awake" || locks[0].record["sleeper"]["resleep"] != nil {
		t.Fatal(work, locks)
	}
	// A marked lane must stay out of *both* records. An observed absence
	// completes the unload without creating a fresh load on the next poll.
	locks = append(locks, restoreLock{"sleeper", 8, map[string]map[string]any{"sleeper": entry("beta", "0", false)}})
	locks[0].record["sleeper"]["unloading"] = float64(3)
	work = prepareLocked(locks, nil, []LaneHold{{ModelScoped: true, Model: "alpha", Lane: "awake"}}, nil, now)
	if work == nil || work.id != "other" || locks[0].record["sleeper"] != nil || locks[1].record["sleeper"] != nil {
		t.Fatal(work, locks)
	}
}

func TestRestoreWaitsWhenLaunchEnvironmentCanRemapGPUs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]any
		canLoad bool
	}{
		{"disjoint", nil, true},
		{"PCI order", map[string]any{"CUDA_DEVICE_ORDER": "PCI_BUS_ID"}, true},
		{"remapped", map[string]any{"CUDA_VISIBLE_DEVICES": "1"}, false},
		{"reordered", map[string]any{"CUDA_DEVICE_ORDER": "FASTEST_FIRST"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := map[string]any{"model": "beta", "gpu_devices": "0", "vllm_config": map[string]any{"env_overrides": tc.env}}
			record := map[string]map[string]any{
				"sleeper": {"lane_config": pending, "sleeping": true, "resleep": true},
				"awake":   {"lane_config": map[string]any{"model": "alpha", "gpu_devices": "1"}},
			}
			locks := []restoreLock{{id: "*", record: record}}
			starting := coldLane{laneTelemetry: laneTelemetry{ID: "sleeper", State: "starting"}, Config: pending}
			work := prepareLocked(locks, []coldLane{starting}, nil, nil, time.Now())
			if tc.canLoad {
				if work == nil || work.id != "awake" || work.command != "add_lane" {
					t.Fatalf("independent GPU blocked: %+v", work)
				}
			} else if work != nil {
				t.Fatalf("overlapping restore dispatched: %+v", work)
			}
		})
	}
}

type wantedRestore struct {
	coldGuardsFunc
	job       *restoreWork
	permitted chan bool
	captured  chan bool
}

func (s wantedRestore) settleRestoreSleep(context.Context, int64, *restoreWork) error { return nil }
func (s wantedRestore) captureLocked(ctx context.Context, _ int64, _ []coldLane, _ map[string]time.Time) (*restoreWork, *lockSnapshot, error) {
	select {
	case s.captured <- true:
	default:
	}
	return s.job, &lockSnapshot{}, nil
}
func (s wantedRestore) restoreStillHeld(ctx context.Context, _ int64, _ *restoreWork) (bool, error) {
	select {
	case v := <-s.permitted:
		return v, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func TestRestoreDispatchPinsTheOriginalConfigAndWaitsForServingStatus(t *testing.T) {
	cfg := map[string]any{"lane_id": "historic", "model": "org/model", "gpu_devices": "0", "vllm_config": map[string]any{"dtype": "half"}}
	store := wantedRestore{coldGuardsFunc: func(context.Context, int64, string, string, bool) (bool, error) { return false, nil }, job: &restoreWork{id: "historic", model: "org/model", command: "add_lane", lock: "*", revision: 9, config: cfg}, permitted: make(chan bool, 1), captured: make(chan bool, 1)}
	r := NewRegistry(time.Minute)
	r.ColdGuards = store
	ctx, peer := coldPeer(t, r)
	var s *session
	for ctx.Err() == nil {
		r.mu.Lock()
		s = r.sessions[7]
		ready := s != nil && s.HasStatus
		r.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-store.captured:
	case <-ctx.Done():
		t.Fatal("first status did not start lock restoration")
	}
	store.permitted <- false
	for ctx.Err() == nil {
		r.mu.Lock()
		clear := s.residency.action == nil
		r.mu.Unlock()
		if clear {
			break
		}
		time.Sleep(time.Millisecond)
	}
	r.reconcileLockedLanes(s)
	store.permitted <- true
	var cmd struct {
		Action string
		ID     string `json:"cmd_id"`
		Params map[string]any
	}
	if e := wsjson.Read(ctx, peer, &cmd); e != nil || cmd.Action != "add_lane" || !reflect.DeepEqual(cmd.Params, cfg) {
		t.Fatal(cmd, e)
	}
	if e := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "success": true, "cmd_id": cmd.ID}); e != nil {
		t.Fatal(e)
	}
	time.Sleep(8 * time.Millisecond)
	r.mu.Lock()
	pending := s.residency.action != nil
	r.mu.Unlock()
	if !pending {
		t.Fatal("restore completed on worker acknowledgement")
	}
	f := coldFixture()
	f["lanes"] = []any{map[string]any{"lane_id": "historic", "model": "org/model", "runtime_state": "loaded", "lane_config": cfg}}
	if e := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": f}); e != nil {
		t.Fatal(e)
	}
	for ctx.Err() == nil {
		r.mu.Lock()
		pending = s.residency.action != nil
		r.mu.Unlock()
		if !pending {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("restore did not settle on confirmed status")
}
