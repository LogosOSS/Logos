package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type probeMeasurement struct {
	Result  map[string]any `json:"result"`
	Profile map[string]any `json:"profile"`
}
type measurePosition func(context.Context, map[string]any, int, bool, string) (probeMeasurement, error)

// Each child measures one TP, without a WebSocket, a provider credential or
// the ability to select any other model for calibration.
func runVLLMProbe(ctx context.Context, plan map[string]any, level int, p2p bool, dir string) (probeMeasurement, error) {
	var result probeMeasurement
	data, err := json.Marshal([]any{plan, level, p2p, dir})
	if err != nil {
		return result, err
	}
	cmd := vllmPython(ctx, "-m", "logos_worker_node.vllm_probe")
	cmd.Env = make([]string, 0, len(os.Environ()))
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "LOGOS_API_KEY=") && !strings.HasPrefix(v, "LOGOS_ADMIN_KEY=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	if home := stringField(plan, "_probe_hf_home"); home != "" {
		cmd.Env = append(cmd.Env, "HF_HOME="+home, "HF_HUB_CACHE="+filepath.Join(home, "hub"))
	}
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 25 * time.Second
	raw, err := cmd.Output()
	if err != nil {
		return result, err
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return result, fmt.Errorf("vLLM probe returned invalid results: %w", err)
	}
	if _, ok := result.Result["success"].(bool); !ok {
		return result, fmt.Errorf("vLLM probe returned no verdict")
	}
	return result, nil
}

// A TP change can alter the entire host footprint. Use one budget for the
// cache copy and the pre-spawn checks inside the vLLM measurement process.
func (e *laneEngine) budgetedProbe(measure measurePosition, check map[string]any, memory func() map[string]any, disk func(string) map[string]any) measurePosition {
	return func(ctx context.Context, plan map[string]any, level int, p2p bool, dir string) (probeMeasurement, error) {
		name := stringField(plan, "model")
		tp, _ := nodeInt(plan["tensor_parallel_size"])
		e.mu.Lock()
		required := e.hostRAMForLoadLocked(name, tp)
		e.mu.Unlock()
		if required == 0 {
			resident, _ := nodeInt(check["host_resident_bytes"])
			required = float64(max(0, resident)) / mib
		}
		plan = maps.Clone(plan)
		plan["_host_ram_mb"] = required
		args, _ := textList(plan["extra_args"])
		source := parseModelSource(args)
		if source.subfolder != "" {
			e.mu.Lock()
			env := e.snapshotEnvLocked(plan["env_overrides"])
			e.mu.Unlock()
			folder, err := ensureSubfolder(ctx, name, source, env)
			if err != nil {
				return probeMeasurement{Result: map[string]any{
					"success": false, "retryable_fatal_reason": "model-download",
					"error": err.Error(), "tensor_parallel_size": tp, "gpu_devices": plan["gpu_devices"],
				}}, nil
			}
			plan["_model_path"] = folder
			plan["extra_args"] = withoutSubfolder(args)
		}
		home := e.prepareProbeCache(ctx, name, required, memory, disk)
		if source.subfolder != "" && home != "" {
			if cached := cachedSubfolder(filepath.Join(home, "hub"), name, source); cached != "" {
				plan["_model_path"] = cached
			} else {
				home = ""
			}
		}
		plan["_probe_hf_home"] = home
		if err := ctx.Err(); err != nil {
			return probeMeasurement{}, err
		}
		if required > 0 {
			mem := memory()
			if available, ok := finiteNumber(mem["available_mb"]); ok && mem["source"] != "unavailable" && available < required {
				return probeMeasurement{Result: map[string]any{
					"success": false, "retryable_fatal_reason": "host-ram-pressure",
					"error":                fmt.Sprintf("Insufficient host RAM for calibration. Need %.0f MiB, only %.0f MiB available.", required, available),
					"tensor_parallel_size": tp, "gpu_devices": plan["gpu_devices"],
				}}, nil
			}
		}
		// Check the original selector and pins again after a long download.
		if source.trust {
			e.mu.Lock()
			_, err := e.modelSourceLocked(name, args)
			e.mu.Unlock()
			if err != nil {
				return probeMeasurement{}, err
			}
		}
		return measure(ctx, plan, level, p2p, dir)
	}
}

func logDirectory() string {
	state := os.Getenv("LOGOS_STATE_DIR")
	if state == "" {
		state = "/app/data"
	}
	return filepath.Join(state, "calibration_logs")
}
func modelLog(dir, model string) string {
	return filepath.Join(dir, strings.ReplaceAll(model, "/", "__")+".log")
}

func fatalMeasurement(r probeMeasurement) bool {
	for _, k := range []string{"unsupported_reason", "retryable_fatal_reason", "node_unhealthy_reason"} {
		if r.Result[k] != nil && r.Result[k] != "" {
			return true
		}
	}
	return false
}

func sweepTP(ctx context.Context, plan map[string]any, n, level int, p2p bool, dir string, measure measurePosition) (probeMeasurement, error) {
	if n < 1 {
		return probeMeasurement{}, fmt.Errorf("no GPU is reserved for measurement")
	}
	if err := os.MkdirAll(dir, 0750); err != nil {
		return probeMeasurement{}, err
	}
	if err := os.WriteFile(modelLog(dir, stringField(plan, "model")), nil, 0640); err != nil {
		return probeMeasurement{}, err
	}
	plan = maps.Clone(plan)
	hardware := 1 << (bits.Len(uint(n)) - 1)
	tp := hardware
	if ceiling, ok := nodeInt(plan["_hf_max_tp_ceiling"]); ok && ceiling > 0 {
		tp = min(tp, ceiling)
	}
	attempt := func(tp int) (probeMeasurement, error) {
		if err := ctx.Err(); err != nil {
			return probeMeasurement{}, err
		}
		plan["tensor_parallel_size"] = tp
		return measure(ctx, plan, level, p2p, dir)
	}
	current, err := attempt(tp)
	if err == nil && current.Result["success"] != true && !fatalMeasurement(current) && tp < hardware {
		tp = hardware
		current, err = attempt(tp)
	}
	for err == nil && current.Result["success"] != true && !fatalMeasurement(current) && current.Result["capacity_oom"] != true && tp > 1 {
		tp /= 2
		current, err = attempt(tp)
	}
	if err != nil || current.Result["success"] != true || fatalMeasurement(current) {
		return current, err
	}
	best := current
	worked := map[int]any{}
	record := func(tp int, r probeMeasurement) {
		if xs, ok := r.Profile["calibrations_by_tp"].([]any); ok && len(xs) > 0 {
			worked[tp] = xs[0]
		}
	}
	record(tp, best)
	for tp > 1 {
		tp /= 2
		trial, err := attempt(tp)
		if err != nil {
			return best, err
		}
		if trial.Result["success"] != true {
			break
		}
		best = trial
		record(tp, trial)
	}
	if len(worked) > 0 {
		runs := make([]any, 0, len(worked))
		for _, tp := range slices.Sorted(maps.Keys(worked)) {
			runs = append(runs, worked[tp])
		}
		best.Profile["calibrations_by_tp"] = runs
	}
	return best, nil
}
