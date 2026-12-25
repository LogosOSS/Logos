package main

import (
	"slices"
	"strings"
	"testing"

	"logos.local/worker/lane"
)

func staticTestLane(t *testing.T) (*laneEngine, lane.Config) {
	t.Helper()
	e, c := newTestLaneEngine(t)
	e.gpu = simulatedInventory(t)
	e.cfg.Worker.MaxLanes = 1
	c.GPUs = "1"
	if _, err := e.add(t.Context(), c, true); err != nil {
		t.Fatal(err)
	}
	return e, c
}

func TestStaticLaneStatusDoesNotRestartOrWake(t *testing.T) {
	e, c := staticTestLane(t)
	ctx, id := t.Context(), c.LaneID()
	probe := map[string]any{"lane_id": id, "updates": map[string]any{}, "require_idle": true}
	active, err := e.Acquire(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Command(ctx, "reconfigure_lane", probe)
	active.release()
	if err != nil {
		t.Fatal("read-only probe rejected a busy lane", err)
	}
	if _, err := e.sleepWake(ctx, id, false, nil); err != nil {
		t.Fatal(err)
	}
	result, err := e.Command(ctx, "reconfigure_lane", probe)
	if err != nil {
		t.Fatal(err)
	}
	status := result.(map[string]any)
	if status["is_static"] != true || status["sleep_state"] != "sleeping" || status["restarted"] == true {
		t.Fatal(status)
	}
	if _, err := e.sleepWake(ctx, id, true, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStaticLaneRestartKeepsPinAndRollsBack(t *testing.T) {
	e, c := staticTestLane(t)
	ctx, id := t.Context(), c.LaneID()
	update := func(values map[string]any) (map[string]any, error) {
		return e.reconfigure(ctx, id, map[string]any{"require_idle": true, "updates": map[string]any{"vllm_config": values}})
	}
	status, err := update(map[string]any{"max_num_seqs": 17})
	if err != nil {
		t.Fatal(err)
	}
	assertServing := func() {
		t.Helper()
		e.mu.Lock()
		defer e.mu.Unlock()
		l := e.lanes[id]
		if l == nil || !l.static || l.state != "loaded" || l.config.GPUs != "1" || l.config.Engine.MaxSeqs != 17 {
			t.Fatalf("static lane was lost or moved: %+v", l)
		}
	}
	if status["is_static"] != true {
		t.Fatal(status)
	}
	assertServing()
	original := e.lanes[id]
	if _, err := update(map[string]any{"tensor_parallel_size": 2}); err == nil || e.lanes[id] != original {
		t.Fatalf("invalid topology reached restart: %v", err)
	}
	e.cfg.Engines.VLLM.Overrides[c.Model] = map[string]any{"tensor_parallel_size": 2}
	if _, err := e.reconfigure(ctx, id, map[string]any{"force_restart": true, "from_node_config": true}); err == nil || e.lanes[id] != original {
		t.Fatalf("node reload dropped the pin: %v", err)
	}
	delete(e.cfg.Engines.VLLM.Overrides, c.Model)
	e.profiles[c.Model] = map[string]any{"residency_source": "calibrated", "tensor_parallel_size": 2}
	if _, err := e.reconfigure(ctx, id, map[string]any{"force_restart": true, "from_node_config": true}); err == nil || e.lanes[id] != original {
		t.Fatalf("profile reload dropped the pin: %v", err)
	}
	delete(e.profiles, c.Model)
	if _, err := update(map[string]any{"extra_args": []string{"fail-model"}}); err == nil {
		t.Fatal("failed child started")
	}
	assertServing()
	if err := e.remove(ctx, id, c.Model); err == nil {
		t.Fatal("static lane became removable")
	}
}

func TestStaticLaneApplyAndCapacity(t *testing.T) {
	e, c := staticTestLane(t)
	ctx, id := t.Context(), c.LaneID()
	if got := e.Hello(ctx)["static_lane_ids"].([]string); !slices.Equal(got, []string{id}) {
		t.Fatal(got)
	}
	result, err := e.apply(ctx, nil)
	if err != nil || result["success"] != true || e.lanes[id] == nil {
		t.Fatal(result, err)
	}
	other := c
	other.ID = nil
	other.Model = "other"
	if _, err := e.add(ctx, other, false); err == nil || !strings.Contains(err.Error(), "MAX_LANES") {
		t.Fatal("static lane did not count toward add", err)
	}
	if _, err := e.apply(ctx, []lane.Config{other}); err == nil || !strings.Contains(err.Error(), "MAX_LANES") {
		t.Fatal("static lane did not count toward apply", err)
	}
	c.Engine.MaxSeqs = 23
	result, err = e.apply(ctx, []lane.Config{c})
	if err != nil || result["success"] != true || e.lanes[id].config.Engine.MaxSeqs != 23 || !e.lanes[id].static {
		t.Fatalf("explicit static change ignored: %v, %v", result, err)
	}
	broken := c
	broken.Engine.Args = []string{"fail-model"}
	result, err = e.apply(ctx, []lane.Config{broken})
	if err != nil || result["success"] != false || result["rolled_back"] != true || !e.lanes[id].static || e.lanes[id].config.GPUs != "1" {
		t.Fatalf("failed static change lost original lane: %v, %v", result, err)
	}
}

func TestStaticLayoutChangeStaysOnAssignedDevices(t *testing.T) {
	e, c := newTestLaneEngine(t)
	e.gpu = simulatedInventory(t)
	c.GPUs = "1,2"
	c.Engine.TP = 2
	if _, err := e.add(t.Context(), c, true); err != nil {
		t.Fatal(err)
	}
	result, err := e.reconfigure(t.Context(), c.LaneID(), map[string]any{"updates": map[string]any{"vllm_config": map[string]any{"tensor_parallel_size": 1}}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := result["lane_config"].(lane.Config)
	if cfg.GPUs != "1,2" || cfg.AutoTP || cfg.Engine.TP != 1 {
		t.Fatalf("manual layout moved a static lane: %+v", cfg)
	}
}

func TestStaticLaneStartupReservesCapacityBeforeDynamicRestore(t *testing.T) {
	e, c := newTestLaneEngine(t)
	if e.cfg.Worker.MaxLanes != 0 {
		t.Fatal("default lane count must be unlimited")
	}
	e.cfg.Worker.MaxLanes = 1
	e.cfg.StaticLanes = []map[string]any{{"lane_id": "fixed", "model": c.Model, "gpu_devices": "0", "vllm_config": map[string]any{"vllm_binary": c.Engine.Binary}}}
	e.cfg.Lanes = []map[string]any{{"lane_id": "fixed", "model": "duplicate"}, {"model": "excess"}}
	if err := e.initialLanes(t.Context()); err != nil {
		t.Fatal(err)
	}
	fixed := e.lanes["fixed"]
	if len(e.lanes) != 1 || fixed == nil || !fixed.static || fixed.config.Model != c.Model {
		t.Fatal("restored lanes displaced the configured static lane")
	}
}
