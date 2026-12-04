package nightly

import (
	"context"
	"errors"
	"fmt"
	"maps"
)

func (a *API) temporaryLane(ctx context.Context, t target, runtime data) (data, error) {
	id := fmt.Sprintf("nightly-%d", t.Pair)
	lanes := arr(runtime["lanes"])
	ids := map[string]bool{}
	var saved data
	for _, v := range lanes {
		lane := obj(v)
		ids[str(lane["lane_id"])] = true
		if saved == nil && lane["model"] == t.Name && sub(lane, "lane_config", "vllm") == true {
			saved = obj(lane["lane_config"])
		}
	}
	for ids[id] {
		id += "-temp"
	}
	if saved != nil {
		c := maps.Clone(saved)
		c["lane_id"] = id
		c["gpu_devices"] = ""
		return c, nil
	}
	if a.Registry == nil {
		return nil, errors.New("worker unavailable")
	}
	return a.Registry.NightlyLaneConfig(ctx, t.Provider, t.Name, id)
}
