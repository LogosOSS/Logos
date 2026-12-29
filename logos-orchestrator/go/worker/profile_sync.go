package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"

	"logos.local/orchestrator/profiles"
)

type liveProfileStore interface {
	ModelProfileStore
	Echo(context.Context, int64, map[string]profiles.Profile) (profiles.EchoResult, error)
}

// A bounded refresh sender keeps the WebSocket reader available to receive the
// very acknowledgements the worker sends in response to a configuration change.
type nodeRefresh struct {
	pending map[string]bool
	signal  chan struct{}
}

func (r *Registry) refresh(s *session, action string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !s.actions[action] || r.sessions[s.Provider] != s {
		return
	}
	s.refresh.pending[action] = true
	select {
	case s.refresh.signal <- struct{}{}:
	default:
	}
}
func (r *Registry) pushUpdates(s *session) {
	for {
		select {
		case <-s.life.Done():
			return
		case <-s.refresh.signal:
		}
		r.mu.Lock()
		pending := s.refresh.pending
		s.refresh.pending = map[string]bool{}
		r.mu.Unlock()
		for _, action := range []string{"sync_node_config", "sync_node_settings", "sync_model_profiles"} {
			if !pending[action] {
				continue
			}
			ctx, stop := context.WithTimeout(s.life, 30*time.Second)
			err := r.pushUpdate(ctx, s, action)
			stop()
			if err != nil && s.life.Err() == nil {
				log.Printf("refresh %s on provider %d: %v", action, s.Provider, err)
			}
		}
	}
}

func (r *Registry) pushUpdate(ctx context.Context, s *session, action string) error {
	var params map[string]any
	switch action {
	case "sync_model_profiles":
		rows, err := r.Profiles.Load(ctx, s.Provider, nil)
		if err != nil {
			return err
		}
		params = map[string]any{"profiles": rows}
	case "sync_node_config":
		data, err := r.Config.Config(ctx, s.Provider)
		if err != nil {
			return err
		}
		params = map[string]any{"entries": data.Entries, "revision": data.Revision, "yaml_imported": data.Imported}
	case "sync_node_settings":
		data, err := r.Settings.Settings(ctx, s.Provider)
		if err != nil {
			return err
		}
		params = map[string]any{"settings": data.Settings, "revision": data.Revision, "yaml_imported": data.Imported}
	}
	reply, err := r.command(ctx, s.Provider, action, params, s)
	if err == nil && !reply.Success {
		return errors.New(reply.Error)
	}
	return err
}

// The socket has one reader. When storage is busy a newer snapshot replaces
// its queued predecessor, carrying forward a one-shot calibration key report.
func (r *Registry) enqueueStatus(s *session, f Frame) {
	// Hello carries the fields inline. Later changes arrive in key_report.
	// Retain the latest change if an occupancy update overtakes the store.
	if f.KeyReport != nil {
		f.Report = *f.KeyReport
		f.KeyReport = nil
	}
	select {
	case old := <-s.profileStatus:
		if f.Report.Keys == nil {
			f.Report = old.Report
		}
	default:
	}
	s.profileStatus <- f
}
func (r *Registry) storeUpdates(s *session) {
	for {
		select {
		case <-s.life.Done():
			return
		case f := <-s.profileStatus:
			if err := r.persistSample(s.life, s, f.Runtime); err != nil && s.life.Err() == nil {
				log.Printf("store GPU status for provider %d: %v", s.Provider, err)
			}
			if err := r.syncReported(s, f); err != nil && s.life.Err() == nil {
				log.Printf("store GPU profiles for provider %d: %v", s.Provider, err)
			}
		}
	}
}
func (r *Registry) syncReported(s *session, f Frame) error {
	if r.Profiles == nil {
		return nil
	}
	r.modelUpdates.RLock()
	defer r.modelUpdates.RUnlock()
	gate := &r.profileLocks[uint64(s.Provider)%uint64(len(r.profileLocks))]
	gate.Lock()
	defer gate.Unlock()
	r.mu.Lock()
	valid := r.sessions[s.Provider] == s
	for model := range s.deletedModels {
		delete(f.Report.Keys, model)
	}
	r.mu.Unlock()
	if !valid {
		return nil
	}
	if len(f.Report.Keys) > 0 {
		if err := r.Profiles.UpdateKeys(s.life, s.Provider, f.Report); err != nil {
			return err
		}
		if err := r.Profiles.Offer(s.life, s.Provider, r.availableModels(s.Provider, f.Report.Keys), r.ShareProfiles); err != nil && s.life.Err() == nil {
			log.Printf("calibration sharing for provider %d: %v", s.Provider, err)
		}
	}
	if f.Type != "hello" && len(f.Report.Keys) > 0 {
		r.refresh(s, "sync_model_profiles")
	}
	if f.Type == "hello" {
		r.refresh(s, "sync_model_profiles")
		if r.Config != nil {
			r.refresh(s, "sync_node_config")
		}
		if r.Settings != nil {
			r.refresh(s, "sync_node_settings")
		}
		return nil
	}
	raw := f.Runtime["model_profiles"]
	if len(raw) == 0 {
		return nil
	}
	sum := sha256.Sum256(raw)
	r.mu.Lock()
	seen := sum == s.profileDigest
	r.mu.Unlock()
	if seen {
		return nil
	}
	var echoes map[string]profiles.Profile
	if err := json.Unmarshal(raw, &echoes); err != nil {
		return err
	}
	r.mu.Lock()
	for model := range s.deletedModels {
		delete(echoes, model)
	}
	r.mu.Unlock()
	if len(echoes) == 0 {
		return nil
	}
	result, err := r.Profiles.Echo(s.life, s.Provider, echoes)
	if err != nil {
		return err
	}
	r.mu.Lock()
	s.profileDigest = sum
	for _, model := range result.Changed {
		delete(s.calibration.pending, model)
	}
	r.mu.Unlock()
	r.announceVerdicts(s, echoes, result.Rejected)
	if len(result.Changed) > 0 {
		// A calibration that the worker finished is stored now. Its key does not change, so no key report announces it.
		r.requestAutoShare(s.Provider)
	}
	if len(result.Changed)+len(result.Rejected) > 0 {
		r.refresh(s, "sync_model_profiles")
	}
	return nil
}
func (r *Registry) forgetProfileDigest(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil {
		s.profileDigest = [32]byte{}
	}
}

func helloActions(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, action := range names {
		out[action] = true
	}
	return out
}

// A pending send also suppresses duplicate sends. A failed send invalidates the
// sample digest so an identical subsequent report can retry it.
type remoteNotice struct{ revision int64 }

func (r *Registry) clearRemoteNotice(key coldKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.remoteNotices, key)
}

func (r *Registry) announceVerdicts(s *session, echoes map[string]profiles.Profile, rejected []string) {
	if r.AnnounceRemoteCode == nil {
		return
	}
	for model, profile := range echoes {
		if slices.Contains(rejected, model) {
			continue
		}
		key := coldKey{s.Provider, model}
		var reason string
		if string(profile["calibration_unsupported"]) != "true" || json.Unmarshal(profile["calibration_unsupported_reason"], &reason) != nil || reason != remoteCodeReason {
			r.clearRemoteNotice(key)
			continue
		}
		var revision int64
		_ = json.Unmarshal(profile["sync_revision"], &revision)
		r.queueRemoteNotice(s, key, revision)
	}
}

func (r *Registry) queueRemoteNotice(s *session, key coldKey, revision int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.Provider] != s || s.deletedModels[key.model] || r.remoteNotices[key] != nil {
		return
	}
	if r.remoteNotices == nil {
		r.remoteNotices = map[coldKey]*remoteNotice{}
	}
	notice := &remoteNotice{revision: revision}
	r.remoteNotices[key] = notice
	go func() {
		if r.AnnounceRemoteCode(s.life, key.provider, key.model, notice.revision) {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.remoteNotices[key] == notice {
			delete(r.remoteNotices, key)
			if live := r.sessions[key.provider]; live != nil {
				live.profileDigest = [32]byte{}
			}
		}
	}()
}
