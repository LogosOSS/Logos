package nightly

import (
	"context"
	"maps"
	"testing"
)

func TestRecoveryReplaysSleepingAndDisplacedLanesWithoutBenchmarkLane(t *testing.T) {
	err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
		lane := func(id, model string, seqs int) data {
			return data{"lane_id": id, "model": model, "active_requests": 0, "runtime_state": "loaded", "sleep_state": "awake",
				"lane_config": data{"lane_id": id, "model": model, "vllm": true, "vllm_config": data{"max_num_seqs": seqs}}}
		}
		awake, lost := lane("asleep", "other", 16), lane("lost", "demo", 16)
		asleep := maps.Clone(awake)
		asleep["sleep_state"], asleep["runtime_state"] = "sleeping", "sleeping"
		defaults, displaced := lane("displaced", "demo", 16), lane("displaced", "demo", 32)
		inventory := func(rows ...any) data { return data{"lanes": rows} }
		ok := func(result data) data { return data{"success": true, "result": result} }
		probe := func(id string) data { return data{"lane_id": id, "updates": data{}, "require_idle": true} }
		serveRecoverySteps(t, ctx, x.api.Registry, inventory(asleep, defaults),
			recoveryStep{"reconfigure_lane", probe("asleep"), ok(asleep)},
			recoveryStep{"wake_lane", data{"lane_id": "asleep"}, ok(awake)},
			recoveryStep{"get_lanes", data{}, ok(inventory(awake, defaults))},
			recoveryStep{"reconfigure_lane", probe("lost"), data{"success": false, "error": "lane \"lost\" not found"}},
			recoveryStep{"add_lane", obj(lost["lane_config"]), ok(lost)},
			recoveryStep{"get_lanes", data{}, ok(inventory(awake, lost, defaults))},
			recoveryStep{"add_lane", obj(displaced["lane_config"]), data{"success": false, "error": "lane already exists"}},
			recoveryStep{"get_lanes", data{}, ok(inventory(awake, lost, defaults))},
			recoveryStep{"reconfigure_lane", data{"lane_id": "displaced", "updates": displaced["lane_config"], "require_idle": true, "force_restart": true}, ok(displaced)},
			recoveryStep{"get_lanes", data{}, ok(inventory(awake, lost, displaced))})
		x.journal = data{"provider_id": 28, "benchmark_lane_mutated": false, "slept_lanes": []any{awake["lane_config"], lost["lane_config"]}, "removed_lanes": []any{displaced["lane_config"]}}
		if e := x.save(ctx, "running"); e != nil {
			return e
		}
		if e := x.reserve(ctx); e != nil {
			return e
		}
		if e := x.finish(ctx, "interrupted_recovered", nil); e != nil {
			return e
		}
		state, e := x.api.statusRow(ctx, x.pair)
		if e == nil && (state["recovery_required"] != false || x.hold.Current()) {
			t.Error("confirmed recovery still blocks the worker", state)
		}
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryKeepsIncompleteDisplacementJournals(t *testing.T) {
	config := data{"lane_id": "displaced", "model": "other"}
	for _, tc := range []struct {
		name    string
		journal data
	}{
		{"malformed list", data{"lane_id": "primary", "removed_lanes": config}},
		{"missing budget lane", data{"gpu_budget": true, "removed_lanes": []any{config}}},
		{"missing temporary lane", data{"temporary_lane": true, "slept_lanes": []any{config}}},
		{"empty", data{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
				serveRecoverySteps(t, ctx, x.api.Registry, data{"lanes": []any{}})
				x.journal = data{"provider_id": 28, "benchmark_lane_mutated": false}
				maps.Copy(x.journal, tc.journal)
				if e := x.save(ctx, "running"); e != nil {
					return e
				}
				if e := x.reserve(ctx); e != nil {
					return e
				}
				failure := x.finish(ctx, "interrupted_recovered", nil)
				state, e := x.api.statusRow(ctx, x.pair)
				if failure == nil || state["status"] != "recovery_required" || state["recovery_required"] != true || !x.hold.Current() {
					t.Errorf("incomplete recovery released the worker: %v, %v", state, failure)
				}
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecoveryResolvesOnlyValidModelDerivedLaneIDs(t *testing.T) {
	config := data{"model": "demo/test:1"}
	journal := data{"provider_id": 28, "benchmark_lane_mutated": false, "removed_lanes": []any{config}}
	lane := data{"lane_id": "demo_test_1", "model": "other", "active_requests": 1, "runtime_state": "loaded", "sleep_state": "awake", "lane_config": data{"model": "other"}}
	if err := validateRestoreLanes(journal); err != nil {
		t.Fatal(err)
	}
	if idleForRecovery(journal, data{"lanes": []any{lane}}) {
		t.Fatal("ignored traffic on a displaced lane identified by model")
	}
	lane["active_requests"] = 0
	if readyLane(lane, config, nil, true) {
		t.Fatal("accepted a replacement model as restored")
	}
	lane["model"], lane["lane_config"] = "demo/test:1", maps.Clone(config)
	if !readyLane(lane, config, nil, true) {
		t.Fatal("rejected a matching model-derived lane")
	}
	config["lane_id"] = 7
	if validateRestoreLanes(journal) == nil {
		t.Fatal("invalid explicit lane ID fell back to the model")
	}
}

func TestScopedTemporaryRecoveryRequiresModelBeforeDeletion(t *testing.T) {
	err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
		serveRecoverySteps(t, ctx, x.api.Registry, data{"lanes": []any{data{"lane_id": "temporary", "model": "other", "active_requests": 1}}})
		if err := x.reserve(ctx); err != nil {
			return err
		}
		x.journal = data{"provider_id": 28, "model_scoped": true, "temporary_lane": true, "lane_id": "temporary", "gpu_budget": true}
		if err := x.save(ctx, "running"); err != nil {
			return err
		}
		failure := x.finish(ctx, "interrupted_recovered", nil)
		state, err := x.api.statusRow(ctx, x.pair)
		if failure == nil || state["status"] != "recovery_required" || state["recovery_required"] != true || !x.hold.Current() {
			t.Errorf("unbound journal released a foreign lane: %v, %v", state, failure)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
