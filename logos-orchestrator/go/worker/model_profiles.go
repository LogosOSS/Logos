package worker

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"logos.local/orchestrator/profiles"
)

type ModelProfileStore interface {
	UpdateKeys(context.Context, int64, profiles.Report) error
	Load(context.Context, int64, []string) (map[string]profiles.Profile, error)
	Offer(context.Context, int64, []string, bool) error
}

type calibrationProgress struct {
	optimisticUntil time.Time
	model           string
	reserved        map[string]bool
	pending         map[string]time.Time
}

func (s *session) noteCalibration(raw json.RawMessage) {
	var f struct{ Event, Model string }
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	p := &s.calibration
	switch f.Event {
	case "calibration_session_started":
		p.optimisticUntil = time.Time{}
		s.calibrating = true
	case "calibration_session_finished", "calibration_session_cancelled":
		p.optimisticUntil = time.Time{}
		s.calibrating = false
		p.model = ""
		clear(p.reserved)
	case "calibration_model_selected", "calibration_model_started":
		p.model = f.Model
		delete(p.reserved, f.Model)
	case "calibration_model_completed", "calibration_model_failed", "calibration_model_skipped", "calibration_model_cancelled":
		if p.model == f.Model {
			p.model = ""
		}
		delete(p.reserved, f.Model)
		if f.Event == "calibration_model_completed" && f.Model != "" {
			if p.pending == nil {
				p.pending = map[string]time.Time{}
			}
			now := time.Now()
			for name, until := range p.pending {
				if !until.After(now) {
					delete(p.pending, name)
				}
			}
			p.pending[f.Model] = now.Add(time.Minute)
		}
	}
}
func (r *Registry) reserveCalibration(id int64, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil {
		if s.calibration.reserved == nil {
			s.calibration.reserved = map[string]bool{}
		}
		s.calibration.reserved[model] = true
	}
}
func (r *Registry) availableModels(id int64, keys map[string]string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	now := time.Now()
	out := make([]string, 0, len(keys))
	for name := range keys {
		if s != nil && (s.calibration.reserved[name] || s.calibrating && s.calibration.model == name || now.Before(s.calibration.pending[name])) {
			continue
		}
		out = append(out, name)
	}
	return out
}

func (a *API) modelProfiles(w http.ResponseWriter, r *http.Request, reserve bool) {
	if !a.secure(r, false) {
		writeJSON(w, 400, map[string]string{"detail": "TLS is required for logosnode auth/session endpoints"})
		return
	}
	var req struct {
		profiles.Report
		Key   *string `json:"shared_key"`
		Model *string `json:"model_name"`
		Hash  string  `json:"calibration_key_hash"`
		GPUs  int     `json:"slice_gpu_count"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&req); err != nil || req.Key == nil || (reserve && req.Model == nil) || len(req.Keys) > 1000 || len(req.Counts) > 1000 || len(req.Fingerprints) > 1000 {
		writeJSON(w, 422, map[string]string{"detail": "Invalid model profiles request"})
		return
	}
	ctx := r.Context()
	node, ok := a.workerIdentity(w, r, *req.Key)
	if !ok {
		return
	}
	gate := &a.Registry.profileLocks[uint64(node.Provider)%uint64(len(a.Registry.profileLocks))]
	gate.Lock()
	defer gate.Unlock()
	a.Registry.forgetProfileDigest(node.Provider)
	var names []string
	if reserve {
		names = []string{*req.Model}
		a.Registry.reserveCalibration(node.Provider, *req.Model)
		req.Report = profiles.Report{}
		if req.Hash != "" {
			req.Keys = map[string]string{*req.Model: req.Hash}
			req.Counts = map[string]int{*req.Model: req.GPUs}
		}
	}
	if len(req.Keys) > 0 {
		if err := a.Profiles.UpdateKeys(ctx, node.Provider, req.Report); err != nil {
			writeJSON(w, 503, map[string]string{"detail": "Profile database unavailable"})
			return
		}
		if !reserve {
			available := a.Registry.availableModels(node.Provider, req.Keys)
			if err := a.Profiles.Offer(ctx, node.Provider, available, a.ShareProfiles); err != nil && ctx.Err() == nil {
				log.Printf("shared calibration for provider %d: %v", node.Provider, err)
			}
		}
	}
	data, err := a.Profiles.Load(ctx, node.Provider, names)
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Profile database unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"profiles": data})
}
