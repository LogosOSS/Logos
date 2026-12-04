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

// A newly added replica can grow to the measured high-water mark of any
// awake sibling. Older workers lacking /proc/meminfo retain GPU-only admission.
func temporaryFits(rt data, model string) bool {
	host := obj(rt["host_memory"])
	available, known := number(host["available_mb"])
	if host["source"] != "proc-meminfo" || !known {
		return true
	}
	profile := obj(sub(rt, "model_profiles", model))
	projected := positive(profile["host_ram_mb"])
	if projected == 0 {
		projected = positive(profile["disk_size_bytes"]) / (1 << 20)
	}
	for _, v := range arr(rt["lanes"]) {
		l := obj(v)
		if l["model"] == model && l["sleep_state"] != "sleeping" && l["runtime_state"] != "sleeping" {
			projected = max(projected, positive(l["host_ram_mb"]))
		}
	}
	return projected == 0 || projected <= available-4096
}
