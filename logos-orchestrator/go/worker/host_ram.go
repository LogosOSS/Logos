package worker

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
)

const hostMarginMB = 4096

type hostCalibration struct {
	TP   int     `json:"tp"`
	Host float64 `json:"host_ram_mb"`
}

func positiveMB(n float64) float64 {
	if n > 0 && !math.IsInf(n, 0) {
		return n
	}
	return 0
}

// Every calibration is already the footprint of all ranks in the process tree.
func (p coldProfile) profileHost(tp int) float64 {
	measured := positiveMB(p.Host)
	if slices.Contains(p.OverriddenFields, "host_ram_mb") {
		return measured
	}
	if tp <= 0 {
		tp = max(1, p.TP)
	}
	for _, run := range p.CalibrationsByTP {
		if run.TP == tp {
			measured = max(measured, positiveMB(run.Host))
		}
	}
	if measured == 0 {
		return positiveMB(float64(p.HostResidentBytes) / (1 << 20))
	}
	return measured
}

func (p coldProfile) hostFootprint(model string, rows []coldLane, tp int, diskFallback bool) float64 {
	estimate := p.profileHost(tp)
	if estimate == 0 && diskFallback {
		estimate = positiveMB(float64(p.Disk) / (1 << 20))
	}
	for _, l := range rows {
		if l.Model == model && l.Sleep != "sleeping" && l.State != "sleeping" {
			estimate = max(estimate, positiveMB(l.Host))
		}
	}
	return estimate
}

func (job *restoreWork) restoreTP() int {
	cfg, _ := job.config["vllm_config"].(map[string]any)
	if tp := int(num(cfg["tensor_parallel_size"])); tp > 0 {
		return tp
	}
	devices, _ := job.config["gpu_devices"].(string)
	ids, _ := gpuSelector(devices)
	return len(ids)
}

func hostAvailableMB(runtime map[string]json.RawMessage) (float64, bool) {
	var host struct {
		Source    string      `json:"source"`
		Available json.Number `json:"available_mb"`
	}
	if json.Unmarshal(runtime["host_memory"], &host) != nil || host.Source != "proc-meminfo" {
		return 0, false
	}
	available, err := host.Available.Float64()
	return available, err == nil && available >= 0 && !math.IsInf(available, 0)
}

func hostHeadroom(runtime map[string]json.RawMessage, pending float64) (float64, bool) {
	available, known := hostAvailableMB(runtime)
	if !known {
		return 0, false
	}
	return max(0, available-hostMarginMB-pending), true
}

func hostFits(runtime map[string]json.RawMessage, required, pending float64) bool {
	if required <= 0 {
		return true
	}
	available, known := hostHeadroom(runtime, pending)
	return !known || required <= available
}

// A waiting request can join one matching load. Every additional copy
// reserves its own footprint, even when both copies serve the same model.
func (s *session) pendingHost(model string) float64 {
	if a := s.residency.action; a != nil && a.model != model {
		return a.hostMB
	}
	for p := range s.pendingLoads {
		if p.model == model {
			return s.reservedHostExcept(p)
		}
	}
	return s.reservedHostExcept(nil)
}

func (s *session) reservedHostExcept(except *coldProposal) float64 {
	var pending float64
	for p := range s.pendingLoads {
		if p != except {
			pending += p.hostMB
		}
	}
	return pending
}

// Recheck at dispatch using both the planned footprint and fresh telemetry.
// Only GPU placement and command parameters need to match exactly.
func (s *session) recheckLoad(plan, current *coldProposal) bool {
	if current == nil || current.action != plan.action || current.model != plan.model || current.lane != plan.lane || !reflect.DeepEqual(current.params, plan.params) {
		return false
	}
	plan.hostMB = max(plan.hostMB, current.hostMB)
	return hostFits(s.Runtime, plan.hostMB, s.reservedHostExcept(plan))
}
