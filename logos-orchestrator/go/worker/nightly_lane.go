package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/bits"
	"strings"
)

// NightlyLaneConfig builds a temporary lane from the worker's last published
// settings. The worker assigns its port and GPUs and checks the live budget.
func (r *Registry) NightlyLaneConfig(ctx context.Context, provider int64, model, lane string) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap, err := r.Snapshot(provider)
	if err != nil {
		return nil, err
	}
	if model == "" || lane == "" || !snap.HasStatus {
		return nil, errors.New("worker has no ready model configuration")
	}
	var rows []coldLane
	_ = json.Unmarshal(snap.Runtime["lanes"], &rows)
	for _, row := range rows {
		if row.Model == model && row.Config["vllm"] == true {
			row.Config["lane_id"] = lane
			row.Config["gpu_devices"] = ""
			return row.Config, nil
		}
	}
	out := map[string]any{"lane_id": lane, "model": model, "vllm": true}
	var models map[string]coldProfile
	_ = json.Unmarshal(snap.Runtime["model_profiles"], &models)
	profile, ok := models[model]
	if !ok {
		return out, nil
	}
	if profile.Engine != "vllm" {
		return nil, errors.New("nightly tuning requires a vLLM model")
	}
	var devices coldDevices
	_ = json.Unmarshal(snap.Runtime["devices"], &devices)
	var total float64
	for _, d := range devices.Devices {
		total += d.Total
	}
	tp := max(1, profile.TP)
	base := cmp.Or(profile.Base, profile.Loaded)
	if tp == 1 && !(profile.Source == "calibrated" && profile.TP == 1) && len(devices.Devices) > 1 && total > 0 {
		nr := len(devices.Devices)
		need := min(nr, int(math.Ceil(base/(.85*total/float64(nr)))))
		if need > 1 {
			tp = min(nr, 1<<bits.Len(uint(need-1)))
		}
	}
	free := math.Inf(1)
	if total <= 0 {
		total = devices.Free
	}
	if total > 0 && base > 0 {
		weight := base
		if profile.Source == "calibrated" {
			weight = max(0., weight-float64(tp)*cmp.Or(profile.KV, profile.MaxKV))
		}
		free = max(0., (total-weight)/float64(tp)-1024)
	}
	// The temporary lane may use a different rank count than the saved profile.
	budget := profile
	budget.TP = tp
	kv, ok := budget.kvConfig(free, 0)
	if !ok {
		// Requests for a temporary lane may reclaim GPUs. Preserve a whole
		// calibrated KV/context pair when current headroom misses the floor.
		budget.ContextFloor = 0
		kv, ok = budget.kvConfig(free, 0)
		if !ok {
			lowest := math.Inf(1)
			for _, p := range profile.Pairs {
				if p.MB > 0 && p.Context > 0 {
					lowest = min(lowest, p.MB)
				}
			}
			if !math.IsInf(lowest, 1) {
				kv, ok = budget.kvConfig(lowest, 0)
			}
		}
	}
	if !ok {
		return nil, errors.New("no usable calibrated KV budget")
	}
	servingOptions(kv, profile, tp, model)
	out["vllm_config"] = kv
	return out, nil
}

func servingOptions(kv map[string]any, p coldProfile, tp int, model string) {
	kv["enable_sleep_mode"] = true
	if tp > 1 {
		kv["tensor_parallel_size"] = tp
		if p.Eager == nil || *p.Eager || p.TP != tp {
			kv["enforce_eager"] = true
		}
	}
	name := strings.ToLower(model)
	if strings.Contains(name, "qwen3") && !strings.Contains(name, "coder") && !strings.Contains(name, "embed") {
		kv["chat_template_kwargs"] = map[string]bool{"enable_thinking": false}
	}
}
