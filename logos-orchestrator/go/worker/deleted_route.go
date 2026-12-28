package worker

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"logos.local/orchestrator/identity"
)

// The application server calls this after committing a catalog deletion.
func (o Operations) modelDeleted(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, o.Secret, "Internal model deletion endpoint disabled") {
		return
	}
	var in struct {
		Name *string `json:"model_name"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if d.Decode(&in) != nil || in.Name == nil || d.Decode(&struct{}{}) != io.EOF {
		writeJSON(w, 422, map[string]string{"detail": "Invalid model deletion request"})
		return
	}
	name := strings.TrimSpace(*in.Name)
	if name == "" {
		writeJSON(w, 400, map[string]string{"detail": "model_name is required"})
		return
	}
	if o.Registry == nil || o.Store == nil {
		writeJSON(w, 503, map[string]string{"detail": "Worker configuration unavailable"})
		return
	}
	ctx := r.Context()
	configured, reset, err := o.deleteModel(ctx, name)
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return
	}
	if resolve := o.Registry.ResolveRemoteCode; resolve != nil {
		affected := slices.Concat(configured, reset)
		slices.Sort(affected)
		for _, id := range slices.Compact(affected) {
			resolve(ctx, id, name)
		}
		// Update notices belong to the model even when no node still lists it.
		resolve(ctx, 0, name)
	}
	if configured == nil {
		configured = []int64{}
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "nodes": configured})
}
