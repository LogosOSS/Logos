package worker

import (
	"encoding/json"
	"slices"
)

// Keep one cold slot occupied until the last independent add_lane completes.
// Worker-wide operations can continue to use s.cold as their exclusion guard.
// The registry mutex protects the slot and the per-lane reservations together.
func (s *session) pendingLoads(yield func(*coldProposal) bool) {
	if s.cold != nil && !yield(s.cold) {
		return
	}
	for _, p := range s.manualPending {
		if p != s.cold && !yield(p) {
			return
		}
	}
}

func (s *session) loadingLane(id string) bool {
	return s.cold != nil && s.cold.lane == id || s.manualPending[id] != nil
}

func (s *session) ownsLoad(p *coldProposal) bool {
	return s.cold == p || s.manualPending[p.lane] == p
}

func (s *session) releaseLoad(p *coldProposal) {
	delete(s.manualPending, p.lane)
	if s.cold == p {
		s.cold = nil
		for _, next := range s.manualPending {
			s.cold = next
			break
		}
	}
}

// Reserve before acknowledging the request. A nil plan with no refusal
// waits for a worker-wide operation or the initial lock snapshot to finish.
func (r *Registry) reserveManual(s *session, model string, kv int64) (*coldProposal, string) {
	if s.restorePending || s.residency.mutating() {
		return nil, ""
	}
	if s.cold != nil && (r.coldApply || s.cold.action != "add_lane") {
		return nil, "A worker-wide lane operation is already in flight."
	}
	plan := manualPlan(s, model, kv)
	if plan == nil {
		if s.cold != nil {
			return nil, "A load is already in flight and no independent GPU placement is available."
		}
		return nil, "No GPU placement has enough free capacity for the requested model and KV cache."
	}
	if s.manualPending == nil {
		s.manualPending = make(map[string]*coldProposal)
	}
	s.manualPending[plan.lane] = plan
	if s.cold == nil {
		s.cold = plan
	}
	return plan, ""
}

// A pending lane owns its ID before the worker reports it. Count the
// reservation only until that lane appears in the live rows.
func (s *session) manualRows(current *coldProposal) []coldLane {
	rows := slices.Clip(s.residency.rows)
	for p := range s.pendingLoads {
		if _, live := s.residency.lane(p.lane); !live && p != current {
			rows = append(rows, coldLane{laneTelemetry: laneTelemetry{ID: p.lane}})
		}
	}
	return rows
}

func (p *coldProposal) selectedGPUs() ([]int, bool) {
	devices, _ := p.params["gpu_devices"].(string)
	return gpuSelector(devices)
}

func (s *session) manualCapacity(d *coldDevices, current *coldProposal) ([]coldLane, bool) {
	s.excludeRestoreGPUs(d)
	rows := d.withRestoreSlots(s.manualRows(current))
	var limit int
	_ = json.Unmarshal(s.Runtime["max_lanes"], &limit)
	if limit > 0 && len(rows) >= limit {
		return nil, false
	}
	unavailable := make(map[int]bool)
	exclude := func(ids []int, known bool) bool {
		for _, id := range ids {
			unavailable[id] = true
		}
		return known && len(ids) > 0
	}
	for _, l := range s.residency.rows {
		if l.Transition != "" || l.State == "starting" && !exclude(l.gpuIDs()) {
			return nil, false
		}
	}
	for p := range s.pendingLoads {
		if p != current && !exclude(p.selectedGPUs()) {
			return nil, false
		}
	}
	var pinned []int
	if current != nil {
		pinned, _ = current.selectedGPUs()
	}
	d.Devices = slices.DeleteFunc(d.Devices, func(gpu coldDevice) bool {
		return unavailable[gpu.Extra.Index] || current != nil && !slices.Contains(pinned, gpu.Extra.Index)
	})
	return rows, len(d.Devices) > 0
}
