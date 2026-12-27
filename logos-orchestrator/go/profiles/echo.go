package profiles

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/lib/pq"
)

var syncFields = []string{"sync_revision", "calibration_id", "calibration_origin", "calibration_stale", "calibration_runtime", "calibration_key", "calibration_key_hash", "calibration_duration_s", "overridden_fields"}

type EchoResult struct{ Changed, Rejected []string }

func profileSources(echo Profile) (reported, stored Profile, overrides []string) {
	reported = maps.Clone(echo)
	for _, k := range syncFields {
		delete(reported, k)
	}
	stored = maps.Clone(reported)
	_ = json.Unmarshal(echo["overridden_fields"], &overrides)
	for _, k := range overrides {
		delete(stored, k)
	}
	if src, present := stored["residency_source"]; present && string(src) != `"hf"` && string(src) != `"calibrated"` {
		stored["residency_source"] = json.RawMessage("null")
	}
	return
}
func (s Store) Echo(ctx context.Context, id int64, values map[string]Profile) (EchoResult, error) {
	var out EchoResult
	if !slices.ContainsFunc(slices.Collect(maps.Values(values)), func(p Profile) bool { return p["sync_revision"] != nil }) {
		return out, nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	for _, name := range slices.Sorted(maps.Keys(values)) {
		echo := values[name]
		if echo == nil {
			continue
		}
		reported, stored, overrides := profileSources(echo)
		raw, err := json.Marshal(stored)
		if err != nil {
			return out, err
		}
		src := sqlText(reported, "residency_source")
		if src != "hf" && src != "calibrated" {
			src = nil
		}
		key, _ := sqlText(echo, "calibration_key_hash").(string)
		var measured *time.Time
		if epoch, ok := number(echo["last_measured_epoch"]); ok && epoch > 0 {
			at := time.Unix(int64(epoch), int64((epoch-float64(int64(epoch)))*1e9)).UTC().Round(time.Microsecond)
			measured = &at
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO model_profiles(provider_id,model_name,base_residency_mb,loaded_vram_mb,sleeping_residual_mb,
		kv_budget_mb,disk_size_bytes,engine,tensor_parallel_size,kv_per_token_bytes,max_context_length,residency_source,measurement_count,last_measured_at,
		observed_gpu_memory_utilization,min_gpu_memory_utilization_to_load,max_reported_context_length,profile,calibration_key_hash,sync_revision,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,coalesce($13,0),$14,$15,$16,$17,$18::jsonb,nullif($19,''),$20,CURRENT_TIMESTAMP)
		ON CONFLICT(provider_id,model_name) DO UPDATE SET
		(base_residency_mb,loaded_vram_mb,sleeping_residual_mb,kv_budget_mb,disk_size_bytes,engine,tensor_parallel_size,kv_per_token_bytes,
		max_context_length,residency_source,measurement_count,last_measured_at,observed_gpu_memory_utilization,min_gpu_memory_utilization_to_load,updated_at)=
		(excluded.base_residency_mb,excluded.loaded_vram_mb,excluded.sleeping_residual_mb,excluded.kv_budget_mb,excluded.disk_size_bytes,excluded.engine,
		excluded.tensor_parallel_size,excluded.kv_per_token_bytes,excluded.max_context_length,excluded.residency_source,excluded.measurement_count,
		excluded.last_measured_at,excluded.observed_gpu_memory_utilization,excluded.min_gpu_memory_utilization_to_load,excluded.updated_at),
		max_reported_context_length=greatest(coalesce(model_profiles.max_reported_context_length,0),excluded.max_reported_context_length),
		profile=excluded.profile||coalesce((SELECT jsonb_object_agg(k.key,k.value) FROM jsonb_each(model_profiles.profile) k WHERE k.key=ANY($21::text[])),'{}'::jsonb),
		calibration_key_hash=coalesce(excluded.calibration_key_hash,model_profiles.calibration_key_hash)
		WHERE model_profiles.sync_revision=excluded.sync_revision`, id, name, sqlNumber(reported, "base_residency_mb"), sqlNumber(reported, "loaded_vram_mb"), sqlNumber(reported, "sleeping_residual_mb"), sqlNumber(reported, "kv_budget_mb"), sqlWhole(reported, "disk_size_bytes"), sqlText(reported, "engine"), sqlWhole(reported, "tensor_parallel_size"), sqlWhole(reported, "kv_per_token_bytes"), sqlWhole(reported, "max_context_length"), src, sqlWhole(reported, "measurement_count"), measured, sqlNumber(reported, "observed_gpu_memory_utilization"), sqlNumber(reported, "min_gpu_memory_utilization_to_load"), highWater(reported), string(raw), key, intField(echo["sync_revision"]), pq.Array(overrides))
		if err != nil {
			return out, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return out, err
		}
		if n == 0 {
			out.Rejected = append(out.Rejected, name)
			continue
		}
		if src == "calibrated" && sqlText(echo, "calibration_origin") == "local" && intField(echo["calibration_id"]) == 0 && key != "" && measured != nil {
			changed, err := recordSnapshot(ctx, tx, id, name, key, *measured, stored, echo)
			if err != nil {
				return out, err
			}
			if changed {
				out.Changed = append(out.Changed, name)
			}
		}
	}
	return out, tx.Commit()
}
func recordSnapshot(ctx context.Context, tx *sql.Tx, id int64, name, key string, at time.Time, stored, echo Profile) (bool, error) {
	measured := Profile{}
	for _, k := range measuredFields {
		if v, ok := stored[k]; ok {
			measured[k] = v
		}
	}
	if footprint := measured["calibrated_footprint_mb"]; len(footprint) > 0 && string(footprint) != "null" {
		measured["base_residency_mb"] = footprint
	}
	raw, err := json.Marshal(measured)
	if err != nil {
		return false, err
	}
	var metadata any
	if body := echo["calibration_key"]; len(body) > 2 && body[0] == '{' {
		metadata = string(body)
	}
	var snapshot int64
	err = tx.QueryRowContext(ctx, `INSERT INTO model_calibrations(model_name,calibration_key_hash,calibration_key,profile,source_provider_id,calibrated_at,calibration_duration_s)
	VALUES($1,$2,$3::jsonb,$4::jsonb,$5,$6,$7) ON CONFLICT(source_provider_id,model_name,calibrated_at) DO NOTHING RETURNING id`, name, key, metadata, string(raw), id, at, sqlNumber(echo, "calibration_duration_s")).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, "SELECT id FROM model_calibrations WHERE source_provider_id=$1 AND model_name=$2 AND calibrated_at=$3", id, name, at).Scan(&snapshot)
	} else if err == nil {
		if base, ok := number(measured["base_residency_mb"]); ok && base > 0 {
			_, err = tx.ExecContext(ctx, `WITH previous AS (SELECT id,profile->>'base_residency_mb' AS base FROM model_calibrations
			WHERE model_name=$1 AND calibration_key_hash=$2 AND id!=$3 AND invalidated_at IS NULL ORDER BY calibrated_at DESC LIMIT 1),
			comparison AS (SELECT id, CASE WHEN pg_input_is_valid(base,'double precision') THEN base::double precision END AS baseline FROM previous)
			UPDATE model_calibrations c SET confirmations=c.confirmations+(abs($4-baseline)<=0.05*baseline)::int,
			divergences=c.divergences+(abs($4-baseline)>0.05*baseline)::int FROM comparison WHERE c.id=comparison.id AND baseline>0`, name, key, snapshot, base)
		}
	}
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE model_profiles SET calibration_id=$3,sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP
	WHERE provider_id=$1 AND model_name=$2 AND calibration_id IS DISTINCT FROM $3`, id, name, snapshot)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}
