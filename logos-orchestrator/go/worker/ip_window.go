package worker

import (
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type ipWindow struct {
	mu        sync.Mutex
	windows   map[string][]time.Time
	lastSweep time.Time
}

// FailureBudget meters completed authentication failures across public API routes.
func FailureBudget(rpm int, trusted []netip.Prefix) func(*http.Request) bool {
	var window ipWindow
	return func(r *http.Request) bool { return window.allow(clientIP(r, trusted), rpm, time.Now()) }
}
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if len(hops) == 1 && hops[0] == "" {
		return host
	}
	current := peer
	for i := len(hops) - 1; i >= 0; i-- {
		if !slices.ContainsFunc(trusted, func(prefix netip.Prefix) bool { return prefix.Contains(current) }) {
			break
		}
		current, err = netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return host
		}
	}
	return current.String()
}
func (h *ipWindow) allow(ip string, rpm int, now time.Time) bool {
	if rpm <= 0 || ip == "" {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.windows == nil {
		h.windows = make(map[string][]time.Time)
	}
	if now.Sub(h.lastSweep) >= 5*time.Minute {
		stale := now.Add(-2 * time.Minute)
		for key, window := range h.windows {
			if len(window) == 0 || window[len(window)-1].Before(stale) {
				delete(h.windows, key)
			}
		}
		h.lastSweep = now
	}
	window := h.windows[ip]
	cutoff := now.Add(-time.Minute)
	first := sort.Search(len(window), func(i int) bool { return !window[i].Before(cutoff) })
	window = window[first:]
	if len(window) >= rpm {
		h.windows[ip] = window
		return false
	}
	h.windows[ip] = append(window, now)
	return true
}
