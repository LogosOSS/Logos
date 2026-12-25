package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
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
	Cloud          func(context.Context) ([]gatewayclient.ProviderHealth, error)
	Registry       *Registry
	Inventory      Inventory
	TrustedProxies []netip.Prefix
	Secret         string
	RPM            int
	ipWindow
}

func (h *Health) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /health", h.public)
	m.HandleFunc("GET /internal/model_health", h.models)
}

func (h *Health) ClientIP(r *http.Request) string     { return clientIP(r, h.TrustedProxies) }
func (h *Health) allow(ip string, now time.Time) bool { return h.ipWindow.allow(ip, h.RPM, now) }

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
	if !h.allow(h.ClientIP(r), time.Now()) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, 429, map[string]string{"detail": fmt.Sprintf("RPM limit reached (%d/60s)", h.RPM)})
		return
	}
	local, configured, _ := h.view(r.Context())
	state := "DOWN"
	var details []string
	if !local {
		details = append(details, "No local provider with a capable model is online.")
	}
	v := map[string]any{"local_models": serviceState(local)}
	if configured {
		providers, e := h.Cloud(r.Context())
		if e != nil {
			details = append(details, "Cloud provider health is unavailable.")
		} else {
			down := 0
			for _, p := range providers {
				if p.State == "down" {
					down++
				}
			}
			v["cloud_providers_total"], v["cloud_providers_down"] = len(providers), down
			switch {
			case down == 0:
				state = "UP"
				if !local {
					details = append(details, "Cloud models may still be served.")
				}
			case down < len(providers):
				state = "DEGRADED"
				details = append(details, "Some cloud providers are failing.")
			default:
				details = append(details, "Every cloud provider is failing.")
			}
		}
	} else if !local {
		details = append(details, "No cloud models are configured.")
	}
	code := 503
	v["status"] = "DOWN"
	if local && (state == "UP" || !configured) {
		code = 200
		v["status"] = "UP"
	} else if local || state != "DOWN" {
		v["status"] = "DEGRADED"
	}
	v["cloud_models"] = state
	if version := os.Getenv("LOGOS_VERSION"); version != "" {
		v["version"] = version
	}
	if len(details) > 0 {
		v["detail"] = strings.Join(details, " ")
	}
	writeJSON(w, code, v)
}
func (h *Health) models(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, h.Secret, "Internal model health endpoint disabled") {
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
