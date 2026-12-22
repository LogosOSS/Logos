package inference

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"logos.local/orchestrator/identity"
)

// MeKeysService reports usage over the same window. RateLimitWindowConsistencyTest checks both values.
const rateLimitWindowSeconds = 60

type sample struct {
	at     time.Time
	tokens int64
}
type usageWindow struct {
	requests []time.Time
	tokens   []sample
	last     time.Time
}
type localQuota struct {
	mu      sync.Mutex
	windows map[int]*usageWindow
	swept   time.Time
}

type localLimits struct {
	id       int
	rpm, tpm *int64
}

func quotaValue(raw map[string]json.RawMessage, unit string, team *int64) *int64 {
	for _, k := range []string{"local_" + unit + "_limit", unit + "_limit"} {
		var v int64
		if json.Unmarshal(raw[k], &v) == nil && v != 0 {
			return &v
		}
	}
	return team
}

func limitsFor(c identity.Caller) localLimits {
	var config map[string]json.RawMessage
	_ = json.Unmarshal(c.Settings, &config)
	return localLimits{
		id:  c.ID,
		rpm: quotaValue(config, "rpm", c.LocalRPM),
		tpm: quotaValue(config, "tpm", c.LocalTPM),
	}
}

// A stream may outlive its admission window. Its tokens count from completion,
// even if another key triggered a sweep while the stream was running.
func (q *localQuota) windowLocked(id int, now time.Time) *usageWindow {
	if q.windows == nil {
		q.windows = map[int]*usageWindow{}
	}
	if now.Sub(q.swept) >= 5*time.Minute {
		for id, w := range q.windows {
			if now.Sub(w.last) > 2*time.Minute {
				delete(q.windows, id)
			}
		}
		q.swept = now
	}
	w := q.windows[id]
	if w == nil {
		w = &usageWindow{}
		q.windows[id] = w
	}
	w.last = now
	return w
}

func (q *localQuota) admit(limits localLimits, now time.Time) (bool, string) {
	rpm, tpm := limits.rpm, limits.tpm
	if rpm == nil && tpm == nil {
		return true, ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	w := q.windowLocked(limits.id, now)
	cutoff := now.Add(-rateLimitWindowSeconds * time.Second)
	w.requests = slices.DeleteFunc(w.requests, func(t time.Time) bool { return t.Before(cutoff) })
	w.tokens = slices.DeleteFunc(w.tokens, func(s sample) bool { return s.at.Before(cutoff) })
	if tpm != nil {
		var used int64
		for _, p := range w.tokens {
			used += p.tokens
		}
		if used >= *tpm {
			return false, fmt.Sprintf("TPM limit reached (%d/%ds)", *tpm, rateLimitWindowSeconds)
		}
	}
	if rpm != nil {
		if int64(len(w.requests)) >= *rpm {
			return false, fmt.Sprintf("RPM limit reached (%d/%ds)", *rpm, rateLimitWindowSeconds)
		}
		w.requests = append(w.requests, now)
	}
	return true, ""
}

func (q *localQuota) record(limits localLimits, n int64, now time.Time) {
	if limits.tpm == nil || n <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	w := q.windowLocked(limits.id, now)
	w.tokens = append(w.tokens, sample{now, n})
}
