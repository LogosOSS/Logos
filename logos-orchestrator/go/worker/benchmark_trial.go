package worker

import (
	"encoding/json"
	"strings"
)

// BenchmarkTrial returns a running child benchmark only while its nightly
// parent owns this exact model on the current live worker session.
func (r *Registry) BenchmarkTrial(provider int64, model string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, err := r.active(provider)
	if err != nil {
		return 0
	}
	h := s.benchmark
	if h == nil || h.parent == nil || h.parent.owner >= 0 || h.owner <= 0 || h.model != model {
		return 0
	}
	return h.owner
}

// CanProposeNightly checks whether a separate, ready model can suggest a
// configuration without sharing a reserved worker or physical accelerator.
func (r *Registry) CanProposeNightly(excluded, provider int64, model string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, err := r.active(provider)
	if err != nil || s.Provider == excluded || !s.HasStatus || s.calibrating || r.cordonedLocked(provider) || r.benchmarkHeldLocked(provider, "", "") {
		return false
	}
	gpus := func(session *session) map[string]bool {
		var hw struct {
			Devices []struct {
				Kind string
				ID   string `json:"device_id"`
			}
		}
		_ = json.Unmarshal(session.Runtime["devices"], &hw)
		ids := map[string]bool{}
		for _, d := range hw.Devices {
			if d.Kind == "nvidia" && strings.HasPrefix(d.ID, "GPU-") {
				ids[d.ID] = true
			}
		}
		return ids
	}
	physical := gpus(s)
	for id, other := range r.sessions {
		if id == excluded || r.benchmarkHeldLocked(id, "", "") {
			if s.Worker != "" && s.Worker == other.Worker {
				return false
			}
			for gpu := range gpus(other) {
				if physical[gpu] {
					return false
				}
			}
		}
	}
	var health struct{ Healthy *bool }
	_ = json.Unmarshal(s.Runtime["node_health"], &health)
	if health.Healthy != nil && !*health.Healthy {
		return false
	}
	var lanes []struct {
		Model      string
		State      string `json:"runtime_state"`
		Sleep      string `json:"sleep_state"`
		Transition any    `json:"transition"`
	}
	_ = json.Unmarshal(s.Runtime["lanes"], &lanes)
	for _, l := range lanes {
		if l.Model == model && (l.State == "loaded" || l.State == "running") && l.Sleep != "sleeping" && l.Transition == nil {
			return true
		}
	}
	return false
}

// HoldTemporaryLoad shares the existing cold-load slot with residency and manual
// loading. Keep it until the new lane is visible so two loaders cannot spend the
// same available host memory before the next worker status.
func (b *BenchmarkReservation) HoldTemporaryLoad() (func(), error) {
	r, s := b.r, b.s
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.Provider] != s || s.benchmark != b || b.owner >= 0 || b.lane == "" {
		return nil, ErrBenchmarkOwner
	}
	if s.cold != nil || s.residency.action != nil {
		return nil, ErrBenchmarkBusy
	}
	claim := &coldProposal{action: "add_lane", model: b.model, lane: b.lane}
	s.cold = claim
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.cold == claim {
			s.cold = nil
			r.wakeScheduler()
		}
	}, nil
}
