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

// Only calibration measurements move between nodes. Per-node hardware observations and operator settings stay local.
var measuredFields = []string{"base_residency_mb", "loaded_vram_mb", "kv_budget_mb", "min_kv_cache_mb", "max_kv_cache_mb", "kv_cache_to_max_model_len_pairs", "calibration_max_model_len", "fixed_calibration_context", "calibration_max_num_seqs", "tensor_parallel_size", "enforce_eager_at_calibration", "sleep_mode_disabled", "engine", "sleeping_residual_mb", "sleep_l1_transient_host_ram_mb", "sleep_l2_transient_host_ram_mb", "host_ram_residual_mb", "cold_load_time_s", "wake_from_sleep_time_s", "residency_source", "last_measured_epoch", "config_fingerprint", "calibrations_by_tp", "calibrated_kv_mb", "calibrated_footprint_mb"}

type nodeMeasurements struct {
	Profile                     Profile
	LinkedID, Source            *int64
	LinkedKey, Key, Fingerprint *string
	GPUs, LinkedTP              int64
	Selection                   Selection
}

func readNode(ctx context.Context, tx *sql.Tx, id int64, model string, lock bool) (nodeMeasurements, error) {
	var n nodeMeasurements
	var raw, capability, overrides []byte
	query := `SELECT p.profile,p.calibration_id,p.calibration_key_hash,coalesce(p.slice_gpu_count,0),p.config_fingerprint,
	c.calibration_key_hash,c.source_provider_id,CASE WHEN c.profile->>'tensor_parallel_size'~'^[0-9]+$' THEN (c.profile->>'tensor_parallel_size')::integer ELSE 1 END,
	coalesce(n.capability,'{}'),coalesce(n.overrides,'{}') FROM model_profiles p LEFT JOIN model_calibrations c ON c.id=p.calibration_id
	LEFT JOIN node_model_config n ON n.provider_id=p.provider_id AND n.model_name=p.model_name WHERE p.provider_id=$1 AND p.model_name=$2`
	if lock {
		query += " FOR UPDATE OF p"
	}
	err := tx.QueryRowContext(ctx, query, id, model).Scan(&raw, &n.LinkedID, &n.Key, &n.GPUs, &n.Fingerprint, &n.LinkedKey, &n.Source, &n.LinkedTP, &capability, &overrides)
	if err != nil {
		return n, err
	}
	var c, o Profile
	err = errors.Join(json.Unmarshal(raw, &n.Profile), json.Unmarshal(capability, &c), json.Unmarshal(overrides, &o))
	n.Selection = Chosen(c, o)
	return n, err
}

type snapshot struct {
	ID      int64
	Profile Profile
}

func pickSnapshot(ctx context.Context, tx *sql.Tx, id int64, model string, n nodeMeasurements) (*snapshot, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,profile FROM model_calibrations WHERE model_name=$1 AND calibration_key_hash=$2 AND invalidated_at IS NULL
	AND source_provider_id IS DISTINCT FROM $3 AND NOT($3::int=ANY(rejected_by))
	AND CASE WHEN profile->>'tensor_parallel_size'~'^[0-9]+$' THEN (profile->>'tensor_parallel_size')::int ELSE 1 END <= $4
	ORDER BY ($5::text IS NOT NULL AND profile->>'config_fingerprint'=$5) DESC NULLS LAST,calibrated_at DESC LIMIT 500`, model, n.Key, id, n.GPUs, n.Fingerprint)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []int64
	for rows.Next() {
		var key int64
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		var p Profile
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if n.Selection.Covered(p) {
			candidates = append(candidates, key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// Invalidation locks the snapshot first and its dependent node rows second.
	for _, key := range candidates {
		var raw []byte
		err = tx.QueryRowContext(ctx, "SELECT profile FROM model_calibrations WHERE id=$1 AND invalidated_at IS NULL FOR UPDATE", key).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s := &snapshot{ID: key}
		return s, json.Unmarshal(raw, &s.Profile)
	}
	return nil, nil
}

func sqlNumber(p Profile, key string) any {
	if n, ok := number(p[key]); ok {
		return n
	}
	return nil
}
func sqlWhole(p Profile, key string) any {
	if n, ok := number(p[key]); ok {
		return int64(n)
	}
	return nil
}
func sqlText(p Profile, key string) any {
	var s *string
	if json.Unmarshal(p[key], &s) == nil && s != nil {
		return *s
	}
	return nil
}
func highWater(p Profile) int64 {
	n := max(intField(p["max_context_length"]), intField(p["calibration_max_model_len"]))
	var pairs []Profile
	_ = json.Unmarshal(p["kv_cache_to_max_model_len_pairs"], &pairs)
	for _, pair := range pairs {
		n = max(n, intField(pair["max_model_len"]))
	}
	return n
}
func storeAdoption(ctx context.Context, tx *sql.Tx, id int64, model string, n nodeMeasurements, s *snapshot) error {
	p := maps.Clone(n.Profile)
	if p == nil {
		p = Profile{}
	}
	for _, k := range measuredFields {
		delete(p, k)
	}
	maps.Copy(p, s.Profile)
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	var measured *time.Time
	if v, ok := number(p["last_measured_epoch"]); ok && v > 0 {
		t := time.Unix(int64(v), int64((v-float64(int64(v)))*1e9)).UTC()
		measured = &t
	}
	source := sqlText(p, "residency_source")
	if source != "calibrated" && source != "hf" {
		source = nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE model_profiles SET profile=$3::jsonb,calibration_id=$4,
	base_residency_mb=$5,loaded_vram_mb=$6,sleeping_residual_mb=$7,kv_budget_mb=$8,disk_size_bytes=$9,
	engine=$10,tensor_parallel_size=$11,kv_per_token_bytes=$12,max_context_length=$13,residency_source=$14,
	last_measured_at=$15,observed_gpu_memory_utilization=$16,min_gpu_memory_utilization_to_load=$17,
	max_reported_context_length=greatest(coalesce(max_reported_context_length,0),$18),sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP
	WHERE provider_id=$1 AND model_name=$2`, id, model, string(raw), s.ID, sqlNumber(p, "base_residency_mb"), sqlNumber(p, "loaded_vram_mb"), sqlNumber(p, "sleeping_residual_mb"), sqlNumber(p, "kv_budget_mb"), sqlWhole(p, "disk_size_bytes"), sqlText(p, "engine"), sqlWhole(p, "tensor_parallel_size"), sqlWhole(p, "kv_per_token_bytes"), sqlWhole(p, "max_context_length"), source, measured, sqlNumber(p, "observed_gpu_memory_utilization"), sqlNumber(p, "min_gpu_memory_utilization_to_load"), highWater(p))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE model_calibrations SET adoptions=adoptions+1 WHERE id=$1", s.ID)
	return err
}

func (s Store) adopt(ctx context.Context, id int64, model string, share bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	hint, err := readNode(ctx, tx, id, model, false)
	if err != nil {
		return err
	}
	if hint.Key == nil || *hint.Key == "" || hint.GPUs <= 0 {
		return nil
	}
	var candidate *snapshot
	if share {
		candidate, err = pickSnapshot(ctx, tx, id, model, hint)
		if err != nil {
			return err
		}
	}
	n, err := readNode(ctx, tx, id, model, true)
	if err != nil {
		return err
	}
	if n.Key == nil || *n.Key != *hint.Key || n.GPUs != hint.GPUs {
		return nil
	}
	if n.LinkedKey != nil && *n.LinkedKey == *n.Key {
		if n.Source != nil && *n.Source == id || n.LinkedTP <= n.GPUs {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE model_profiles SET profile=profile-$3::text[],base_residency_mb=NULL,loaded_vram_mb=NULL,
		sleeping_residual_mb=NULL,kv_budget_mb=NULL,engine=NULL,tensor_parallel_size=NULL,residency_source=NULL,last_measured_at=NULL,
		calibration_id=NULL,sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP WHERE provider_id=$1 AND model_name=$2`, id, model, pq.Array(measuredFields))
		if err != nil {
			return err
		}
		n.LinkedID = nil
		for _, k := range measuredFields {
			delete(n.Profile, k)
		}
	}
	if candidate != nil && string(n.Profile["calibration_unsupported"]) != "true" && (n.LinkedID != nil || sqlText(n.Profile, "residency_source") != "calibrated") {
		if err := storeAdoption(ctx, tx, id, model, n, candidate); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s Store) Offer(ctx context.Context, id int64, models []string, share bool) error {
	if len(models) == 0 {
		return nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT p.model_name FROM model_profiles p LEFT JOIN model_calibrations c ON c.id=p.calibration_id
	WHERE p.provider_id=$1 AND p.model_name=ANY($2) AND p.calibration_key_hash IS NOT NULL AND p.slice_gpu_count>0
	AND (c.calibration_key_hash IS DISTINCT FROM p.calibration_key_hash OR (c.source_provider_id IS DISTINCT FROM p.provider_id
	AND CASE WHEN c.profile->>'tensor_parallel_size'~'^[0-9]+$' THEN (c.profile->>'tensor_parallel_size')::int ELSE 1 END > p.slice_gpu_count))`, id, pq.Array(models))
	if err != nil {
		return err
	}
	defer rows.Close()
	var targets []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return err
		}
		targets = append(targets, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	slices.Sort(targets)
	for _, model := range targets {
		if err := s.adopt(ctx, id, model, share); err != nil {
			return err
		}
	}
	return nil
}
