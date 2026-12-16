package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

type statusObserver interface {
	BridgeStatus() (revision, countRevision uint64, counts map[string]int, changes <-chan struct{})
}

func (s *workerSession) events() []map[string]any {
	if e, ok := s.b.engine.(interface{ BridgeEvents() []map[string]any }); ok {
		return e.BridgeEvents()
	}
	return nil
}
func (s *workerSession) status(payload map[string]any, force bool) error {
	h := s.b.engine.Hello(s.ctx)
	frame := map[string]any{"type": "status", "worker_id": s.id, "capabilities_models": h["capabilities_models"], "configured_models": h["configured_models"], "calibrating": h["calibrating"], "runtime": payload}
	keys := map[string]any{}
	for _, k := range []string{"calibration_key_hashes", "config_fingerprints", "slice_gpu_counts"} {
		if v, ok := h[k]; ok {
			keys[k] = v
		}
	}
	keyData, _ := json.Marshal(keys)
	sig, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	changed := !bytes.Equal(keyData, s.lastKeys)
	if !force && !changed && bytes.Equal(sig, s.lastStatus) {
		return nil
	}
	if changed && len(keys) > 0 {
		frame["key_report"] = keys
	}
	if err = s.send(frame); err != nil {
		return err
	}
	s.lastStatus, s.lastKeys, s.lastRuntime = sig, keyData, payload
	stamp := time.Now().UTC()
	s.lastSent.Store(&stamp)
	return nil
}

func (s *workerSession) statusLoopStart() error {
	payload, err := s.runtime(s.ctx)
	if err != nil {
		return err
	}
	return s.status(payload, true)
}

func patchCounts(previous map[string]any, counts map[string]int) map[string]any {
	p := maps.Clone(previous)
	switch lanes := previous["lanes"].(type) {
	case []map[string]any:
		newLanes := slices.Clone(lanes)
		for i, lane := range lanes {
			newLanes[i] = maps.Clone(lane)
			newLanes[i]["active_requests"] = counts[stringField(lane, "lane_id")]
		}
		p["lanes"] = newLanes
	case []any:
		newLanes := slices.Clone(lanes)
		for i, raw := range lanes {
			if lane, ok := raw.(map[string]any); ok {
				clone := maps.Clone(lane)
				clone["active_requests"] = counts[stringField(lane, "lane_id")]
				newLanes[i] = clone
			}
		}
		p["lanes"] = newLanes
	}
	if cap, ok := p["capacity"].(map[string]any); ok {
		clone := maps.Clone(cap)
		total := 0
		for _, count := range counts {
			total += count
		}
		clone["active_requests"] = total
		p["capacity"] = clone
	}
	return p
}

func defaultInterval(actual, fallback time.Duration) time.Duration {
	if actual <= 0 {
		return fallback
	}
	return max(time.Second, actual)
}

func (s *workerSession) periodic(interval time.Duration, push func() error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if push() != nil {
				return
			}
		}
	}
}

func (s *workerSession) startTelemetry(backlog []map[string]any) {
	s.requests.Go(func() {
		s.periodic(defaultInterval(s.b.cfg.Heartbeat, 5*time.Second), func() error {
			return s.send(map[string]any{"type": "heartbeat", "worker_id": s.id, "timestamp": time.Now().UTC().Format(time.RFC3339Nano)})
		})
	})
	if e, ok := s.b.engine.(interface {
		BridgeMetrics(context.Context) (string, error)
	}); ok {
		s.requests.Go(func() {
			s.periodic(defaultInterval(s.b.cfg.Metrics, 15*time.Second), func() error {
				out, err := e.BridgeMetrics(s.ctx)
				if err != nil {
					return nil
				}
				return s.send(map[string]any{"type": "vllm_metrics", "worker_id": s.id, "metrics_text": out})
			})
		})
	}
	s.requests.Go(func() {
		replay := map[string]bool{}
		for _, ev := range backlog {
			replay[stringField(ev, "event_id")] = true
		}
		sent := map[string]bool{}
		s.periodic(time.Second, func() error {
			current := map[string]bool{}
			for _, ev := range s.events() {
				id := stringField(ev, "event_id")
				if id == "" {
					continue
				}
				current[id] = true
				if !sent[id] {
					if err := s.send(map[string]any{"type": "event", "worker_id": s.id, "event": ev, "replay": replay[id]}); err != nil {
						return err
					}
				}
			}
			sent = current
			return nil
		})
	})
}

func (s *workerSession) statusUpdates(revision, countRevision uint64, changed <-chan struct{}) {
	observer, _ := s.b.engine.(statusObserver)
	refresh := time.NewTicker(defaultInterval(s.b.cfg.Refresh, 15*time.Second))
	defer refresh.Stop()
	for {
		full := false
		select {
		case <-s.ctx.Done():
			return
		case <-refresh.C:
			full = true
		case <-changed:
			newRev, newCount, counts, next := observer.BridgeStatus()
			if newRev != revision {
				full = true
			} else if newCount != countRevision {
				if s.status(patchCounts(s.lastRuntime, counts), true) != nil {
					return
				}
			}
			revision, countRevision, changed = newRev, newCount, next
		}
		if full {
			r, err := s.runtime(s.ctx)
			if err == nil && s.status(r, false) != nil {
				return
			}
		}
	}
}
