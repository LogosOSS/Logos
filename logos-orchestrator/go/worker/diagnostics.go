package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"logos.local/orchestrator/identity"
)

type LocalProvider struct {
	ID   int64  `json:"provider_id"`
	Name string `json:"name"`
	Kind string `json:"provider_type"`
}

type localStatus struct {
	LocalProvider
	Connected   bool       `json:"connected"`
	State       string     `json:"connection_state"`
	Heartbeat   *time.Time `json:"last_heartbeat"`
	ConnectedAt *time.Time `json:"connected_at"`
	StartedAt   *string    `json:"worker_started_at"`
	Checksum    *string    `json:"worker_version_checksum"`
	Calibrating bool       `json:"calibrating"`
}

func (r *Registry) providerStatus(provider LocalProvider) localStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := localStatus{LocalProvider: provider, State: "offline"}
	if s := r.sessions[provider.ID]; s != nil {
		heartbeat, connected := s.Heartbeat, s.connected
		out.Heartbeat, out.ConnectedAt = &heartbeat, &connected
		out.Calibrating = s.calibrating
		if time.Since(heartbeat) <= r.stale {
			out.Connected, out.State = true, "online"
		}
		_ = json.Unmarshal(s.Runtime["process_started_at"], &out.StartedAt)
		_ = json.Unmarshal(s.Runtime["version_checksum"], &out.Checksum)
	}
	return out
}

type ProbeWriter interface {
	WriteProbe(context.Context, int64, string, *time.Time, []byte, *string) error
}
type DiagnosticStore interface {
	LocalProviders(context.Context) ([]LocalProvider, error)
	ProbeLogs(context.Context, string) ([]json.RawMessage, error)
}

func captureProbe(ctx context.Context, store ProbeWriter, provider int64, raw json.RawMessage) error {
	var event struct{ Event, Model, Timestamp, Details string }
	if json.Unmarshal(raw, &event) != nil || event.Event != "calibration_probe_log" || strings.TrimSpace(event.Model) == "" {
		return nil
	}
	payload := map[string]json.RawMessage{}
	if event.Details != "" {
		if err := json.Unmarshal([]byte(event.Details), &payload); err != nil {
			return err
		}
		if payload == nil {
			return nil
		}
	}
	var text *string
	if raw, ok := payload["log_text"]; ok {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		if text != nil && *text == "" {
			text = nil
		}
		delete(payload, "log_text")
	}
	var recorded *time.Time
	if ts, err := time.Parse(time.RFC3339Nano, event.Timestamp); err == nil {
		recorded = &ts
	}
	summary, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return store.WriteProbe(ctx, provider, strings.TrimSpace(event.Model), recorded, summary, text)
}

func (p Postgres) LocalProviders(ctx context.Context) ([]LocalProvider, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT id,name,provider_type::text FROM providers
	WHERE lower(provider_type::text) IN ('logosnode','node','node_controller','logos_worker_node') ORDER BY lower(name),id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []LocalProvider{}
	for rows.Next() {
		var node LocalProvider
		if err := rows.Scan(&node.ID, &node.Name, &node.Kind); err != nil {
			return nil, err
		}
		result = append(result, node)
	}
	return result, rows.Err()
}
func (p Postgres) WriteProbe(ctx context.Context, id int64, model string, at *time.Time, summary []byte, text *string) error {
	_, err := p.DB.ExecContext(ctx, `INSERT INTO calibration_probe_logs
	(provider_id,model_name,success,probe_command,error,unsupported_reason,node_unhealthy_reason,observed_reason,summary,log_text,recorded_at,updated_at)
	SELECT $1,$2,coalesce((data->>'success')::boolean,false),nullif(data->>'probe_command',''),nullif(data->>'error',''),
	data->>'unsupported_reason',data->>'node_unhealthy_reason',data->>'observed_reason',data,$4,$5,CURRENT_TIMESTAMP FROM (SELECT $3::jsonb AS data) summary
	ON CONFLICT (provider_id,model_name) DO UPDATE SET
	(success,probe_command,error,unsupported_reason,node_unhealthy_reason,observed_reason,summary,log_text,recorded_at,updated_at)=
	(EXCLUDED.success,EXCLUDED.probe_command,EXCLUDED.error,EXCLUDED.unsupported_reason,EXCLUDED.node_unhealthy_reason,EXCLUDED.observed_reason,EXCLUDED.summary,EXCLUDED.log_text,EXCLUDED.recorded_at,EXCLUDED.updated_at)
	WHERE calibration_probe_logs.recorded_at IS NULL OR EXCLUDED.recorded_at IS NULL OR EXCLUDED.recorded_at>calibration_probe_logs.recorded_at`, id, model, string(summary), text, at)
	return err
}

func (p Postgres) ProbeLogs(ctx context.Context, model string) ([]json.RawMessage, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT row_to_json(entry) FROM (
	SELECT l.provider_id,p.name AS provider_name,l.success,l.probe_command,l.error,l.summary,l.log_text,
	l.unsupported_reason,l.node_unhealthy_reason,l.observed_reason,l.summary->'stages' AS stages,l.recorded_at,l.updated_at
	FROM calibration_probe_logs l JOIN providers p ON p.id=l.provider_id WHERE l.model_name=$1 ORDER BY l.provider_id
	) entry`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []json.RawMessage{}
	for rows.Next() {
		var row json.RawMessage
		if err := rows.Scan(&row); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

type Diagnostics struct {
	Registry *Registry
	Store    DiagnosticStore
	Secret   string
}

func (d *Diagnostics) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /internal/provider_status", d.providers)
	m.HandleFunc("GET /internal/compatibility_precheck", d.compatibility)
	m.HandleFunc("GET /internal/calibration_probe_logs", d.probes)
	m.HandleFunc("GET /internal/calibration_probe_logs/fetch", d.fetch)
}
func (d *Diagnostics) providers(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, d.Secret, "Internal provider status endpoint disabled") {
		return
	}
	nodes, err := d.Store.LocalProviders(r.Context())
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return
	}
	out := make([]localStatus, 0, len(nodes))
	for _, p := range nodes {
		out = append(out, d.Registry.providerStatus(p))
	}
	writeJSON(w, 200, map[string]any{"providers": out})
}
func (d *Diagnostics) probes(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, d.Secret, "Internal endpoint disabled") {
		return
	}
	if !r.URL.Query().Has("model_name") {
		writeJSON(w, 422, map[string]string{"detail": "model_name is required"})
		return
	}
	logs, err := d.Store.ProbeLogs(r.Context(), r.URL.Query().Get("model_name"))
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"logs": logs})
}
func (d *Diagnostics) fetch(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, d.Secret, "Internal endpoint disabled") {
		return
	}
	q := r.URL.Query()
	id, err := strconv.ParseInt(q.Get("provider_id"), 10, 64)
	if err != nil || !q.Has("model_name") {
		writeJSON(w, 422, map[string]string{"detail": "provider_id and model_name are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	f, err := d.Registry.Command(ctx, id, "get_calibration_log", map[string]any{"model_name": q.Get("model_name")})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		writeJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}
	if !f.Success {
		writeJSON(w, 404, map[string]string{"error": f.Error})
		return
	}
	var data struct {
		Text string `json:"log_text"`
	}
	if len(f.Result) > 0 && json.Unmarshal(f.Result, &data) != nil {
		writeJSON(w, 502, map[string]string{"error": "Invalid worker probe log response"})
		return
	}
	writeJSON(w, 200, map[string]string{"log_text": data.Text})
}

func (d *Diagnostics) compatibility(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, d.Secret, "Internal endpoint disabled") {
		return
	}
	q := r.URL.Query()
	if !q.Has("model_name") {
		writeJSON(w, 422, map[string]string{"detail": "model_name is required"})
		return
	}
	var ids []int64
	if q.Has("provider_id") {
		id, err := strconv.ParseInt(q.Get("provider_id"), 10, 64)
		if err != nil {
			writeJSON(w, 422, map[string]string{"detail": "provider_id must be an integer"})
			return
		}
		ids = []int64{id}
	} else {
		d.Registry.mu.Lock()
		ids = slices.Sorted(maps.Keys(d.Registry.sessions))
		d.Registry.mu.Unlock()
	}
	model := q.Get("model_name")
	results := make([]map[string]any, len(ids))
	var group sync.WaitGroup
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	for i, id := range ids {
		group.Go(func() { results[i] = d.checkCompatibility(ctx, id, model) })
	}
	group.Wait()
	writeJSON(w, 200, map[string]any{"model": model, "results": results})
}
func (d *Diagnostics) checkCompatibility(ctx context.Context, id int64, model string) map[string]any {
	name := strconv.FormatInt(id, 10)
	d.Registry.mu.Lock()
	if s := d.Registry.sessions[id]; s != nil && s.Worker != "" {
		name = s.Worker
	}
	d.Registry.mu.Unlock()
	out := map[string]any{"provider_id": id, "provider_name": name}
	f, err := d.Registry.Command(ctx, id, "run_compatibility_precheck", map[string]any{"model": model})
	switch {
	case errors.Is(err, ErrOffline) || errors.Is(err, ErrStale):
		out["error"] = "Worker not connected"
	case err != nil:
		out["error"] = err.Error()
	case !f.Success:
		out["error"] = f.Error
	default:
		var reply any
		if err := json.Unmarshal(f.Result, &reply); err == nil {
			if fields, ok := reply.(map[string]any); ok {
				maps.Copy(out, fields)
				return out
			}
		}
		typ := "NoneType"
		switch reply.(type) {
		case []any:
			typ = "list"
		case string:
			typ = "str"
		case bool:
			typ = "bool"
		case float64:
			typ = "number"
		}
		out["error"] = fmt.Sprintf("Worker returned an unexpected response type: %s", typ)
	}
	out["ok"] = false
	return out
}
