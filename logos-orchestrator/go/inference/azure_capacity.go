package inference

import (
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Only responses from a pinned deployment can inform its next automatic
// selection. The gateway still owns admission, requests and settlement.
type azureTarget struct {
	provider int64
	route    string
}

// The catalog uses model:<id> when an Azure endpoint lacks a deployment
// name. Only a named route can be eligible without quota observations.
func (id azureTarget) registered() bool {
	name, ok := strings.CutPrefix(id.route, "route:")
	return ok && name != ""
}

type remainingQuota struct {
	value   int64
	expires time.Time
}

func (q *remainingQuota) update(raw string, now time.Time) {
	if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
		*q = remainingQuota{value: n, expires: now.Add(time.Minute)}
	}
}

type azureQuota struct{ requests, tokens remainingQuota }

type azureCapacity struct {
	mu       sync.RWMutex
	byTarget map[azureTarget]azureQuota
	sweepAt  time.Time
}

func (c *azureCapacity) observe(id azureTarget, h http.Header, now time.Time) {
	if !id.registered() {
		return
	}
	requests, tokens := h.Get("X-Ratelimit-Remaining-Requests"), h.Get("X-Ratelimit-Remaining-Tokens")
	if requests == "" && tokens == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byTarget == nil {
		c.byTarget = make(map[azureTarget]azureQuota)
	}
	if !now.Before(c.sweepAt) {
		maps.DeleteFunc(c.byTarget, func(_ azureTarget, q azureQuota) bool {
			return !now.Before(q.requests.expires) && !now.Before(q.tokens.expires)
		})
		c.sweepAt = now.Add(time.Minute)
	}
	// A missing or malformed header must not renew the other dimension.
	q := c.byTarget[id]
	q.requests.update(requests, now)
	q.tokens.update(tokens, now)
	c.byTarget[id] = q
}

func (c *azureCapacity) wait(id azureTarget, now time.Time) (seconds float64, available bool) {
	if !id.registered() {
		return 0, false
	}
	c.mu.RLock()
	q := c.byTarget[id]
	c.mu.RUnlock()
	if now.Before(q.tokens.expires) && q.tokens.value <= 0 {
		return 0, false
	}
	if now.Before(q.requests.expires) {
		if q.requests.value <= 0 {
			return 0, false
		}
		if q.requests.value <= 10 {
			return 5, true
		}
	}
	return 0.3, true
}

type quotaResponse struct {
	http.ResponseWriter
	capacity *azureCapacity
	target   azureTarget
}

// Leave flushing and deadlines to the original streaming writer.
func (w *quotaResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *quotaResponse) WriteHeader(code int) {
	if code >= 200 {
		w.capacity.observe(w.target, w.Header(), time.Now())
	}
	w.ResponseWriter.WriteHeader(code)
}
