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

// Full reports and count updates share a single writer. A delta references
// the last full report on this connection, never a global or previous session.
func (s *workerSession) status(payload map[string]any, force bool, counts map[string]int) error {
	h := s.b.engine.Hello(s.ctx)
	frame := map[string]any{"type": "status", "worker_id": s.id, "capabilities_models": h["capabilities_models"], "configured_models": h["configured_models"], "calibrating": h["calibrating"]}
	keys := map[string]any{}
	for _, k := range []string{"calibration_key_hashes", "config_fingerprints", "slice_gpu_counts"} {
		if v, ok := h[k]; ok {
			keys[k] = v
		}
	}
	keyData, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	changed := !bytes.Equal(keyData, s.lastKeys)
	if counts != nil {
		if !changed && bytes.Equal(metadata, s.lastMetadata) && s.conn.Subprotocol() == laneCountsProtocol {
			// A coalesced increment and decrement may leave all counts unchanged.
			// Still send the whole set to renew the scheduler's forwarding budget.
			if err = s.send(map[string]any{"type": "lane_counts", "counts": counts}); err != nil {
				return err
			}
			s.lastStatus = nil // The next full frame must pass deduplication.
			stamp := time.Now().UTC()
			s.lastSent.Store(&stamp)
			return nil
		}
		payload = patchCounts(payload, counts)
	}
	frame["runtime"] = payload
	sig, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if !force && !changed && bytes.Equal(sig, s.lastStatus) {
		return nil
	}
	if changed && len(keys) > 0 {
		frame["key_report"] = keys
	}
	if err = s.send(frame); err != nil {
		return err
	}
	s.lastStatus, s.lastKeys, s.lastMetadata, s.lastRuntime = sig, keyData, metadata, payload
	stamp := time.Now().UTC()
	s.lastSent.Store(&stamp)
	return nil
}

func (s *workerSession) statusLoopStart() error {
	payload, err := s.runtime(s.ctx)
	if err != nil {
		return err
	}
	return s.status(payload, true, nil)
}

// Count-only snapshots cannot certify a lifecycle change. Compare against
// the revision actually reported: a probe can overlap a replacement, or a
// previous full refresh may have failed after the observer advanced.
func sameCountLanes(runtime map[string]any, revision uint64, counts map[string]int) bool {
	last, ok := runtime["lifecycle_revision"].(uint64)
	if !ok || last != revision || len(counts) == 0 {
		return false
	}
	seen := make(map[string]bool, len(counts))
	check := func(lane map[string]any) bool {
		id := stringField(lane, "lane_id")
		count, present := counts[id]
		if id == "" || seen[id] || !present || count < 0 {
			return false
		}
		seen[id] = true
		return true
	}
	switch lanes := runtime["lanes"].(type) {
	case []map[string]any:
		for _, lane := range lanes {
			if !check(lane) {
				return false
			}
		}
	case []any:
		for _, raw := range lanes {
			lane, ok := raw.(map[string]any)
			if !ok || !check(lane) {
				return false
			}
		}
	default:
		return false
	}
	return len(seen) == len(counts)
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
		full, force := false, false
		select {
		case <-s.ctx.Done():
			return
		case <-refresh.C:
			full = true
		case <-changed:
			newRev, newCount, counts, next := observer.BridgeStatus()
			if newRev != revision {
				full, force = true, true
			} else if newCount != countRevision {
				if s.conn.Subprotocol() == laneCountsProtocol && !sameCountLanes(s.lastRuntime, newRev, counts) {
					full, force = true, true
				} else if s.status(s.lastRuntime, true, counts) != nil {
					return
				}
			}
			revision, countRevision, changed = newRev, newCount, next
		}
		if full {
			r, err := s.runtime(s.ctx)
			if err == nil && s.status(r, force, nil) != nil {
				return
			}
		}
	}
}
