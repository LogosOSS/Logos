package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/lib/pq"
	"logos.local/orchestrator/profiles"
)

type rootNodeStore interface {
	AdminUser(context.Context, string) (*int64, error)
	ClearUnsupportedRevision(context.Context, int64, string) (*int64, error)
	ResetProfiles(context.Context, int64, []string) ([]string, error)
	InvalidateProfile(context.Context, int64, string) ([]profiles.Affected, error)
}

func (p Postgres) AdminUser(ctx context.Context, key string) (*int64, error) {
	var id int64
	err := p.DB.QueryRowContext(ctx, `SELECT u.id FROM api_keys k JOIN users u ON u.id=k.user_id
        WHERE k.key_value=$1 AND k.is_active AND k.internal_service IS NULL AND u.role='logos_admin'`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}
func (p Postgres) ClearUnsupportedRevision(ctx context.Context, id int64, model string) (*int64, error) {
	return clearUnsupportedRevision(ctx, p.DB, id, model, "")
}

func clearUnsupportedRevision(ctx context.Context, db configReader, id int64, model, reason string) (*int64, error) {
	var revision int64
	err := db.QueryRowContext(ctx, `UPDATE model_profiles SET profile=profile-'calibration_unsupported'-'calibration_unsupported_reason',sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP
        WHERE provider_id=$1 AND model_name=$2 AND profile->>'calibration_unsupported' IS NOT NULL
        AND ($3::text='' OR profile->>'calibration_unsupported_reason'=$3) RETURNING sync_revision`, id, model, reason).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &revision, nil
}

const (
	resetProfileFieldsSQL = `UPDATE model_profiles SET profile='{}'::jsonb,base_residency_mb=NULL,loaded_vram_mb=NULL,sleeping_residual_mb=NULL,kv_budget_mb=NULL,disk_size_bytes=NULL,
        engine=NULL,tensor_parallel_size=NULL,kv_per_token_bytes=NULL,max_context_length=NULL,residency_source=NULL,last_measured_at=NULL,observed_gpu_memory_utilization=NULL,
        min_gpu_memory_utilization_to_load=NULL,measurement_count=0,calibration_id=NULL,sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP
        `
	resetProviderProfilesSQL     = resetProfileFieldsSQL + `WHERE provider_id=$1 AND ($2::text[] IS NULL OR model_name=ANY($2)) RETURNING model_name`
	resetDeletedModelProfilesSQL = resetProfileFieldsSQL + `WHERE model_name=$1 RETURNING provider_id`
)

func (p Postgres) ResetProfiles(ctx context.Context, id int64, names []string) ([]string, error) {
	rows, err := p.DB.QueryContext(ctx, resetProviderProfilesSQL, id, pq.Array(names))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err = rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
func (p Postgres) InvalidateProfile(ctx context.Context, id int64, reason string) ([]profiles.Affected, error) {
	return (profiles.Store{DB: p.DB}).Invalidate(ctx, id, reason)
}

type rootNodeInput struct {
	configurationInput
	Key         *string  `json:"logos_key"`
	Name        *string  `json:"model_name"`
	Models      []string `json:"model_names"`
	Calibration *int64   `json:"calibration_id"`
	Reason      *string  `json:"reason"`
	Lane        *string  `json:"lane_id"`
}

func (o Operations) rootNodeRoutes(m *http.ServeMux) {
	for _, action := range []string{"calibrate_uncalibrated", "stop_calibration", "calibration-sharing", "model-profiles/reset", "model-profiles/clear-unsupported", "model-calibrations/invalidate", "node-config/replace", "lanes/delete"} {
		m.HandleFunc("POST "+nodePath+action, func(w http.ResponseWriter, r *http.Request) { o.rootAction(w, r, action) })
	}
}
func (o Operations) refreshModels(id int64) {
	r := o.Registry
	r.forgetProfileDigest(id)
	if s, ok := o.opSession(id); ok && r.Profiles != nil {
		r.refresh(s, "sync_model_profiles")
	}
}
func (o Operations) rootAction(w http.ResponseWriter, r *http.Request, action string) {
	var in rootNodeInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&in); err != nil || in.Key == nil || action != "calibration-sharing" && action != "model-calibrations/invalidate" && in.Provider == nil ||
		action == "model-calibrations/invalidate" && in.Calibration == nil || action == "model-profiles/clear-unsupported" && in.Name == nil || action == "lanes/delete" && in.Lane == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid node administration request"})
		return
	}
	ctx := r.Context()
	uid, err := o.Store.AdminUser(ctx, *in.Key)
	if err != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	if uid == nil {
		writeJSON(w, 403, map[string]string{"detail": "Logos Admin access required"})
		return
	}
	var result any
	switch action {
	case "node-config/replace":
		in.configurationInput.User = uid
		o.applyConfiguration(w, r, "node_config", true, in.configurationInput)
		return
	case "calibrate_uncalibrated", "stop_calibration":
		o.runCalibration(w, r, action, calibrationInput{Provider: in.Provider})
		return
	case "lanes/delete":
		s, ok := o.opSession(*in.Provider)
		if !ok {
			opError(w, 503, "Worker not connected")
			return
		}
		holds, e := o.Store.LaneHolds(ctx, s.Provider)
		if e != nil {
			opError(w, 503, "Could not read benchmark reservations")
			return
		}
		o.Registry.mu.Lock()
		runtime := s.Runtime
		o.Registry.mu.Unlock()
		if why := mutationHeld(holds, runtime, "delete_lane", laneRequest{Lane: in.Lane}); why != "" {
			opError(w, 502, why)
			return
		}
		call, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		f, e := o.unload(call, s, *in.Lane, nil)
		o.commandResponse(w, f, e)
		return
	case "calibration-sharing":
		result = map[string]bool{"shared_profiles": o.Registry.ShareProfiles}
	case "model-profiles/clear-unsupported":
		rev, e := o.Store.ClearUnsupportedRevision(ctx, *in.Provider, *in.Name)
		err = e
		if err == nil {
			if rev == nil {
				opError(w, 404, fmt.Sprintf("%s is not marked unsupported on provider %d", *in.Name, *in.Provider))
				return
			}
			o.refreshModels(*in.Provider)
			result = map[string]any{"sync_revision": *rev, "provider_id": *in.Provider, "model_name": *in.Name}
		}
	case "model-profiles/reset":
		names, e := o.Store.ResetProfiles(ctx, *in.Provider, in.Models)
		err = e
		if err == nil && len(names) > 0 {
			o.refreshModels(*in.Provider)
		}
		result = map[string]any{"provider_id": *in.Provider, "reset": names, "shared_profiles": o.Registry.ShareProfiles}
	case "model-calibrations/invalidate":
		reason := "invalidated by admin"
		if in.Reason != nil {
			reason = *in.Reason
		}
		affected, e := o.Store.InvalidateProfile(ctx, *in.Calibration, reason)
		err = e
		if err == nil {
			seen := map[int64]bool{}
			for _, p := range affected {
				if !seen[p.Provider] {
					o.refreshModels(p.Provider)
					seen[p.Provider] = true
				}
			}
		}
		result = map[string]any{"calibration_id": *in.Calibration, "affected": affected}
	}
	if err != nil {
		opError(w, 503, "Profile database unavailable")
		return
	}
	writeJSON(w, 200, result)
}
