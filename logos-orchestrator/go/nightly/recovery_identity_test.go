package nightly

import (
	"context"
	"testing"
)

func TestUnboundTemporaryRecoveryCannotDeleteByID(t *testing.T) {
	for name, journal := range map[string]data{
		"missing model":      {},
		"no scoped fallback": {"model_scoped": true, "lane_config": data{"model": "demo"}},
		"invalid model":      {"model": 3},
		"blank model":        {"model": "  "},
		"conflicting model":  {"model": "demo", "lane_config": data{"model": "other"}},
		"conflicting ID":     {"model": "demo", "lane_config": data{"model": "demo", "lane_id": "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			journal["lane_id"], journal["temporary_lane"] = "temporary", true
			if validateRestoreLanes(journal) == nil {
				t.Fatal("unbound journal authorizes a delete without a model")
			}
		})
	}
}

func TestRecoveryReleaseRejectsReusedLaneWithSameSettings(t *testing.T) {
	journal := data{"model": "demo", "lane_id": "dynamic", "vllm_config": data{"dtype": "auto"}}
	replacement := data{"lane_id": "dynamic", "model": "other", "lane_config": data{"model": "other", "vllm_config": data{"dtype": "auto"}}}
	if originalLanes(journal, data{"lanes": []any{replacement}}) == nil {
		t.Fatal("matching settings alone released a lane serving another model")
	}
	replacement["model"] = "demo"
	if originalLanes(journal, data{"lanes": []any{replacement}}) == nil {
		t.Fatal("conflicting model in the lane configuration")
	}
	obj(replacement["lane_config"])["model"] = "demo"
	if originalLanes(journal, data{"lanes": []any{replacement, replacement}}) == nil {
		t.Fatal("duplicate lane identities accepted")
	}
	if err := originalLanes(journal, data{"lanes": []any{replacement}}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerWideRecoveryPreservesReassignedTemporaryLane(t *testing.T) {
	for name, journal := range map[string]data{
		"journal model":       {"model": "demo"},
		"saved configuration": {"lane_config": data{"lane_id": "temporary", "model": "demo"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
				runtime := data{"lanes": []any{data{"lane_id": "temporary", "model": "other", "runtime_state": "loaded", "active_requests": 0}}}
				serveRecoverySteps(t, ctx, x.api.Registry, runtime,
					recoveryStep{"delete_lane", data{"lane_id": "temporary", "expected_model": "demo"}, data{"success": false, "reason_code": "nightly_lane_identity", "error": "model changed"}},
					recoveryStep{"get_lanes", data{}, data{"success": true, "result": runtime}})
				journal["provider_id"], journal["temporary_lane"], journal["lane_id"] = 28, true, "temporary"
				x.journal = journal
				if err := x.reserve(ctx); err != nil {
					return err
				}
				return x.restore(ctx, journal)
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
