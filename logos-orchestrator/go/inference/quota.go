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

func quotaValue(raw map[string]json.RawMessage, unit string, team *int64) *int64 {
	for _, k := range []string{"local_" + unit + "_limit", unit + "_limit"} {
		var v int64
		if json.Unmarshal(raw[k], &v) == nil && v != 0 {
			return &v
		}
	}
	return team
}
func (q *localQuota) admit(c identity.Caller, now time.Time) (bool, string) {
	var config map[string]json.RawMessage
	_ = json.Unmarshal(c.Settings, &config)
	rpm, tpm := quotaValue(config, "rpm", c.LocalRPM), quotaValue(config, "tpm", c.LocalTPM)
	if rpm == nil && tpm == nil {
		return true, ""
	}
	q.mu.Lock()
	defer q.mu.Unlock()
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
	w := q.windows[c.ID]
	if w == nil {
		w = &usageWindow{}
		q.windows[c.ID] = w
	}
	w.last = now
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
func (q *localQuota) record(id int, n int64, now time.Time) {
	if n <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if w := q.windows[id]; w != nil {
		w.tokens = append(w.tokens, sample{now, n})
		w.last = now
	}
}
