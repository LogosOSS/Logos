package nightly

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestParallelWaveCancelsAndJoinsSiblingsBeforeReturning(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	primary, cleanup := errors.New("execution failed"), errors.New("cleanup failed")
	started, restored := make(chan struct{}), make(chan struct{})
	err := runWave(ctx, map[int64]int64{31: 7, 32: 8}, func(run context.Context, id int64) error {
		if id == 31 {
			select {
			case <-started:
				return primary
			case <-run.Done():
				return run.Err()
			}
		}
		close(started)
		<-run.Done()
		defer close(restored)
		if !errors.Is(run.Err(), context.Canceled) {
			return run.Err()
		}
		return cleanup
	})
	if !errors.Is(err, primary) || !errors.Is(err, cleanup) || ctx.Err() != nil {
		t.Fatalf("did not cancel and join both workers: %v", err)
	}
	select {
	case <-restored:
	default:
		t.Fatal("released cluster lease before sibling cleanup")
	}
}

func TestRotationMaintainsSequentialBlocksAndResumesPriorPlan(t *testing.T) {
	day := "2026-10-21"
	rows := []schedule{{pair: 31, provider: 7}, {pair: 32, provider: 7}, {pair: 33, provider: 8}}
	eligible := []placement{{31, 7}, {32, 7}, {33, 8}}
	check := func(free, parallel int, want ...[]int64) {
		t.Helper()
		got := workerBlocks(rows, eligible, day, free, parallel)
		if len(got) != len(want) {
			t.Fatalf("eligible blocks: %v, want %v", got, want)
		}
		for i, b := range got {
			if !slices.Equal(b.members, want[i]) {
				t.Fatalf("worker block %d: %v, want %v", i, b.members, want[i])
			}
		}
	}
	check(2, 1, []int64{31, 32})
	check(2, 2, []int64{31}, []int64{33})
	check(3, 2, []int64{31, 32}, []int64{33})
	rows[0].day = day
	rows[0].optimizer = data{"nightly_session": data{"date": day, "worker_id": 7, "worker_plan": []any{32, 31}}}
	eligible = []placement{{33, 8}, {31, 7}, {32, 7}}
	check(1, 1, []int64{32, 31})
	check(0, 1, []int64{31})
	rows[0].state = capacityWaiting
	check(1, 1, []int64{32, 31})
}

func TestRotationExcludesUnavailablePairsAndReopensEditedWindows(t *testing.T) {
	now := time.Date(2026, 10, 21, 6, 0, 0, 0, time.UTC)
	day := now.Format(time.DateOnly)
	s := schedule{enabled: true, day: day, state: "failed", revision: 4, lastRevision: 4}
	if s.claimable(now, day) || !s.usesSlot(day) {
		t.Fatal("failed pair reclaimed or quota lost")
	}
	s.revision++
	if !s.claimable(now, day) {
		t.Fatal("edited window did not reopen")
	}
	s.recovery = data{"mutated": true}
	if s.claimable(now, day) {
		t.Fatal("bypassed recovery")
	}
	s.recovery = nil
	s.lastRevision = s.revision
	s.state, s.updated = capacityWaiting, now
	s.optimizer = data{"nightly_session": data{"slot_released": true}}
	if s.usesSlot(day) || s.claimable(now.Add(59*time.Second), day) || !s.claimable(now.Add(time.Minute), day) {
		t.Fatal("capacity cooldown or released quota not honored")
	}
	s.enabled = false
	if s.claimable(now.Add(time.Minute), day) {
		t.Fatal("disabled pair reclaimed")
	}
	s.enabled, s.day, s.state = true, "", "unavailable"
	if s.usesSlot(day) || !s.claimable(now, day) {
		t.Fatal("unavailable worker consumed quota or could not reconnect")
	}
}

func TestLockedWarmLaneMayBeReusedWhenUnshared(t *testing.T) {
	warm := data{"lane_id": "warm", "model": "demo", "runtime_state": "loaded", "occupied_gpu_devices": "0", "lane_config": data{"vllm": true}}
	other := data{"lane_id": "other", "model": "other", "runtime_state": "running", "occupied_gpu_devices": "1"}
	runtime := data{"lanes": []any{warm, other}}
	locked := map[string]bool{"warm": true}
	if selectedLane(runtime, "demo", locked)["lane_id"] != "warm" || !idleForRecovery(data{"model": "demo"}, data{"lanes": []any{other}}) {
		t.Fatal("unshared warm or missing lane was blocked")
	}
	other["occupied_gpu_devices"] = "0"
	if selectedLane(runtime, "demo", locked) != nil {
		t.Fatal("overlapping production lane may not be displaced")
	}
}
