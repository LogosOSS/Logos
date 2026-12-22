package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"logos.local/orchestrator/identity"
)

// ContextWindow describes active limits and the largest observed profile for a model.
type ContextWindow struct {
	Min     int `json:"current_min,omitempty"`
	Max     int `json:"current_max,omitempty"`
	Overall int `json:"overall,omitempty"`
}

func (w ContextWindow) merge(other ContextWindow) ContextWindow {
	if other.Min > 0 && (w.Min == 0 || other.Min < w.Min) {
		w.Min = other.Min
	}
	w.Max = max(w.Max, other.Max)
	w.Overall = max(w.Overall, other.Overall)
	return w
}

const cloudWindows = `SELECT model_name, COALESCE(min(context_current_min) FILTER (WHERE context_current_min>0),0),
	COALESCE(max(context_current_max) FILTER (WHERE context_current_max>0),0),
	COALESCE(max(context_overall) FILTER (WHERE context_overall>0),0) FROM cloud_model_context GROUP BY model_name`
const historicWindows = `SELECT model_name,0,0,max(max_reported_context_length) FROM model_profiles
	WHERE max_reported_context_length>0 GROUP BY model_name`
const catalogWindows = `SELECT m.name,min(c.max_input_tokens),min(c.max_input_tokens),min(c.max_input_tokens)
	FROM model_capabilities c JOIN models m ON m.id=c.model_id JOIN model_provider mp ON mp.model_id=m.id
	JOIN providers p ON p.id=mp.provider_id WHERE p.provider_type='cloud' AND c.max_input_tokens>0 GROUP BY m.name`

type WindowStore interface {
	readWindows(context.Context, string) (map[string]ContextWindow, error)
}

func (p Postgres) readWindows(ctx context.Context, query string) (map[string]ContextWindow, error) {
	rows, err := p.DB.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]ContextWindow{}
	for rows.Next() {
		var name string
		var w ContextWindow
		if err := rows.Scan(&name, &w.Min, &w.Max, &w.Overall); err != nil {
			return nil, err
		}
		if w == (ContextWindow{}) {
			continue
		}
		result[name] = w
	}
	return result, rows.Err()
}

type windowSource struct {
	mu     sync.Mutex
	until  time.Time
	values map[string]ContextWindow
}

func (s *windowSource) load(ctx context.Context, db WindowStore, query string) map[string]ContextWindow {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.until) {
		return s.values
	}
	values, err := db.readWindows(ctx, query)
	if err != nil {
		return nil
	}
	s.values = values
	s.until = time.Now().Add(10 * time.Second)
	return values
}

type ContextWindows struct {
	Registry                 *Registry
	Store                    WindowStore
	Secret                   string
	cloud, historic, catalog windowSource
}

func (c *ContextWindows) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /internal/model_context_windows", c.get)
}

type contextProfile struct {
	Native     json.RawMessage `json:"max_context_length"`
	Calibrated json.RawMessage `json:"calibration_max_model_len"`
	Pairs      []struct {
		Length json.RawMessage `json:"max_model_len"`
	} `json:"kv_cache_to_max_model_len_pairs"`
}

func reportedTokens(raw json.RawMessage) int {
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return max(0, int(n))
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return 0
	}
	number, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	return max(0, number)
}
func runtimeWindows(runtime map[string]json.RawMessage, stats map[string]ContextWindow) {
	var profiles map[string]contextProfile
	_ = json.Unmarshal(runtime["model_profiles"], &profiles)
	for name, p := range profiles {
		n := max(reportedTokens(p.Native), reportedTokens(p.Calibrated))
		for _, kv := range p.Pairs {
			n = max(n, reportedTokens(kv.Length))
		}
		if n > 0 {
			stats[name] = stats[name].merge(ContextWindow{Overall: n})
		}
	}
	var lanes []struct {
		Model   string
		Length  json.RawMessage `json:"context_length"`
		Metrics struct {
			Length json.RawMessage `json:"max_model_len"`
		} `json:"backend_metrics"`
	}
	_ = json.Unmarshal(runtime["lanes"], &lanes)
	for _, lane := range lanes {
		if lane.Model == "" {
			continue
		}
		n := reportedTokens(lane.Metrics.Length)
		if n == 0 {
			n = reportedTokens(lane.Length)
			if n == 4096 {
				n = 0
			}
		}
		if n == 0 {
			p := profiles[lane.Model]
			n = reportedTokens(p.Calibrated)
			if n == 0 {
				n = reportedTokens(p.Native)
			}
		}
		if n > 0 {
			stats[lane.Model] = stats[lane.Model].merge(ContextWindow{Min: n, Max: n})
		}
	}
}
func (r *Registry) runtimes() []map[string]json.RawMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]map[string]json.RawMessage, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s.Runtime)
	}
	return out
}
func (c *ContextWindows) get(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, c.Secret, "Internal endpoint disabled") {
		return
	}
	stats := c.Stats(r.Context())
	windows := map[string]int{}
	for name, value := range stats {
		if value.Min > 0 {
			windows[name] = value.Min
		}
	}
	writeJSON(w, 200, map[string]any{"windows": windows, "stats": stats})
}

// A cloud upstream may publish only its guaranteed window. Fill missing
// bounds before merging so a narrower local lane cannot cap its maximum.
func (w ContextWindow) withCloudDefaults() ContextWindow {
	if w.Max == 0 {
		w.Max = w.Min
	}
	if w.Overall == 0 {
		w.Overall = w.Max
	}
	return w
}

func (c *ContextWindows) Stats(ctx context.Context) map[string]ContextWindow {
	stats := map[string]ContextWindow{}
	for _, rt := range c.Registry.runtimes() {
		runtimeWindows(rt, stats)
	}
	for name, cloud := range c.cloud.load(ctx, c.Store, cloudWindows) {
		stats[name] = stats[name].merge(cloud.withCloudDefaults())
	}
	for name, historic := range c.historic.load(ctx, c.Store, historicWindows) {
		stats[name] = stats[name].merge(historic)
	}
	for name, catalog := range c.catalog.load(ctx, c.Store, catalogWindows) {
		if _, present := stats[name]; !present {
			stats[name] = catalog
		}
	}
	return stats
}
