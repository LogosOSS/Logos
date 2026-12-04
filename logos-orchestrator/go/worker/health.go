package worker

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Inventory contains one row for every provider, including nodes with zero
// deployments. Legacy worker provider types belong to the local inventory.
type Deployment struct {
	Provider int64
	Local    bool
	Model    *string
}
type Inventory interface {
	Deployments(context.Context) ([]Deployment, error)
}

func (p Postgres) Deployments(ctx context.Context) ([]Deployment, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT p.id, lower(p.provider_type::text) IN ('logosnode','node','node_controller','logos_worker_node'), m.name
 FROM providers p LEFT JOIN model_provider mp ON mp.provider_id=p.id
 AND (p.provider_type!='logosnode' OR EXISTS(SELECT FROM logosnode_provider_keys k WHERE k.provider_id=p.id))
 LEFT JOIN models m ON m.id=mp.model_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var data []Deployment
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(&d.Provider, &d.Local, &d.Model); err != nil {
			return nil, err
		}
		data = append(data, d)
	}
	return data, rows.Err()
}

type Health struct {
	Registry       *Registry
	Inventory      Inventory
	TrustedProxies []netip.Prefix
	Secret         string
	RPM            int
	mu             sync.Mutex
	windows        map[string][]time.Time
	lastSweep      time.Time
}

func (h *Health) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /health", h.public)
	m.HandleFunc("GET /internal/model_health", h.models)
}

func (h *Health) clientIP(r *http.Request) string {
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
		if !slices.ContainsFunc(h.TrustedProxies, func(prefix netip.Prefix) bool { return prefix.Contains(current) }) {
			break
		}
		current, err = netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return host
		}
	}
	return current.String()
}
func (h *Health) allow(ip string, now time.Time) bool {
	if h.RPM <= 0 || ip == "" {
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
	if len(window) >= h.RPM {
		h.windows[ip] = window
		return false
	}
	h.windows[ip] = append(window, now)
	return true
}

const (
	down = iota
	degraded
	up
)

var labels = [...]string{"DOWN", "DEGRADED", "UP"}

type providerHealth struct {
	models  map[string]int
	serving bool
}

func providerStatus(s Snapshot) providerHealth {
	p := providerHealth{models: make(map[string]int, len(s.Capabilities)), serving: len(s.Capabilities) > 0}
	for _, name := range s.Capabilities {
		p.models[name] = degraded
	}
	var health struct{ Healthy *bool }
	_ = json.Unmarshal(s.Runtime["node_health"], &health)
	if health.Healthy != nil && !*health.Healthy {
		return p
	}
	var lanes []struct {
		Model string
		State string `json:"runtime_state"`
	}
	_ = json.Unmarshal(s.Runtime["lanes"], &lanes)
	for _, lane := range lanes {
		name := strings.TrimSpace(lane.Model)
		state := strings.TrimSpace(lane.State)
		if _, ok := p.models[name]; ok && (state == "loaded" || state == "running" || state == "sleeping") {
			p.models[name] = up
		}
	}
	return p
}

func (h *Health) view(ctx context.Context) (bool, bool, map[string]int) {
	catalog, err := h.Inventory.Deployments(ctx)
	if err != nil {
		return false, false, nil
	}
	local, cloud := false, false
	models := map[string]int{}
	workers := map[int64]providerHealth{}
	for _, d := range catalog {
		status := up
		if d.Local {
			p, ok := workers[d.Provider]
			if !ok {
				snap, err := h.Registry.Snapshot(d.Provider)
				if err == nil {
					p = providerStatus(snap)
				}
				workers[d.Provider] = p
			}
			local = local || p.serving
			if d.Model != nil {
				status = p.models[*d.Model]
			}
		} else if d.Model != nil {
			cloud = true
		}
		if d.Model != nil {
			if name := strings.TrimSpace(*d.Model); name != "" {
				models[name] = max(models[name], status)
			}
		}
	}
	return local, cloud, models
}
func serviceState(v bool) string {
	if v {
		return labels[up]
	}
	return labels[down]
}
func (h *Health) public(w http.ResponseWriter, r *http.Request) {
	if !h.allow(h.clientIP(r), time.Now()) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, 429, map[string]string{"detail": fmt.Sprintf("RPM limit reached (%d/60s)", h.RPM)})
		return
	}
	local, cloud, _ := h.view(r.Context())
	v := map[string]string{"status": serviceState(local), "local_models": serviceState(local), "cloud_models": serviceState(cloud)}
	code := 200
	if !local {
		code = 503
		v["detail"] = "No local provider with a capable model is online."
		if cloud {
			v["detail"] += " Cloud models may still be served."
		} else {
			v["detail"] += " No cloud models are configured."
		}
	}
	writeJSON(w, code, v)
}
func (h *Health) models(w http.ResponseWriter, r *http.Request) {
	if h.Secret == "" {
		writeJSON(w, 403, map[string]string{"detail": "Internal model health endpoint disabled"})
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !hmac.Equal([]byte(token), []byte(h.Secret)) {
		writeJSON(w, 401, map[string]string{"detail": "Invalid or missing internal secret"})
		return
	}
	local, _, models := h.view(r.Context())
	type model struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	results := make([]model, 0, len(models))
	for name, status := range models {
		results = append(results, model{name, labels[status]})
	}
	slices.SortFunc(results, func(a, b model) int { return strings.Compare(a.Name, b.Name) })
	code := 200
	if !local {
		code = 503
	}
	writeJSON(w, code, map[string]any{"models": results})
}
