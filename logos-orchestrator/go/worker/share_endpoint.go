package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"logos.local/orchestrator/profiles"
)

type shareSource struct {
	Platform string
	Profile  profiles.Profile
}

type shareProvider struct {
	ID             int64
	Name, Platform string
}

// shareSource reads the platform and the effective profile of a model on a node.
func (p Postgres) shareSource(ctx context.Context, id int64, model string) (shareSource, error) {
	var src shareSource
	err := p.DB.QueryRowContext(ctx, `SELECT coalesce(node_platform,'') FROM providers WHERE id=$1 AND provider_type='logosnode'`, id).Scan(&src.Platform)
	if err != nil {
		return src, err
	}
	loaded, err := (profiles.Store{DB: p.DB}).Load(ctx, id, []string{model})
	src.Profile = loaded[model]
	return src, err
}

// shareProviders lists the other worker nodes with the platform stored for them.
func (p Postgres) shareProviders(ctx context.Context, except int64) ([]shareProvider, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT id,coalesce(name,''),coalesce(node_platform,'') FROM providers WHERE provider_type='logosnode' AND id<>$1 ORDER BY id`, except)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []shareProvider
	for rows.Next() {
		var v shareProvider
		if err = rows.Scan(&v.ID, &v.Name, &v.Platform); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// poolMemory is the memory of the GPUs that a node pool selector allows: "" and "all" allow every GPU, "none" no GPU.
func poolMemory(gpus []map[string]any, selector string) []float64 {
	selector = strings.ToLower(strings.ReplaceAll(selector, " ", ""))
	every := selector == "" || selector == "all"
	allowed := map[int]bool{}
	if !every {
		for _, part := range strings.Split(selector, ",") {
			if n, err := strconv.Atoi(part); err == nil {
				allowed[n] = true
			}
		}
	}
	var out []float64
	for i, g := range gpus {
		index := i
		switch v := g["index"].(type) {
		case int:
			index = v
		case float64:
			index = int(v)
		}
		total, _ := g["total_mb"].(float64)
		if total > 0 && (every || allowed[index]) {
			out = append(out, total)
		}
	}
	return out
}

// shareCheck tells, for a model that is calibrated on one node, which other nodes could run the same configuration.
func (o Operations) shareCheck(w http.ResponseWriter, q *http.Request) {
	var in struct {
		Provider *int64 `json:"provider_id"`
		Model    string `json:"model"`
	}
	if !o.read(w, q, &in) {
		return
	}
	if in.Provider == nil || strings.TrimSpace(in.Model) == "" {
		writeJSON(w, 422, map[string]string{"detail": "Invalid provider ID or model"})
		return
	}
	id, ctx := *in.Provider, q.Context()
	src, err := o.Store.shareSource(ctx, id, in.Model)
	if errors.Is(err, sql.ErrNoRows) {
		opError(w, 404, fmt.Sprintf("Provider %d not found", id))
		return
	}
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	proof, reason := shareProofFor(in.Model, src.Platform, src.Profile)
	findings := []ShareFinding{}
	if reason == "" {
		providers, err := o.Store.shareProviders(ctx, id)
		if err != nil {
			opError(w, 503, "Provider database unavailable")
			return
		}
		for _, p := range providers {
			target := shareTarget{Provider: p.ID, Name: p.Name, Platform: p.Platform}
			if s, ok := o.opSession(p.ID); ok {
				target.Online = true
				o.Registry.mu.Lock()
				gpus := gpuInsights(s.Runtime)
				o.Registry.mu.Unlock()
				selector := ""
				if settings, err := o.Store.Settings(ctx, p.ID); err == nil {
					_ = json.Unmarshal(settings.Settings["gpu_devices"], &selector)
				}
				target.GPUMB = poolMemory(gpus, selector)
			}
			findings = append(findings, checkShare(proof, target))
		}
	}
	writeJSON(w, 200, map[string]any{"provider_id": id, "model": in.Model, "proven": reason == "", "reason": reason,
		"proof": map[string]any{"platform": proof.Platform, "tensor_parallel_size": proof.TP, "kv_cache_mb": proof.KVMB}, "findings": findings})
}
