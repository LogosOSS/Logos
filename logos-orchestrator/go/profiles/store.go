package profiles

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lib/pq"
)

type Store struct{ DB *sql.DB }
type Report struct {
	Keys         map[string]string `json:"calibration_key_hashes"`
	Counts       map[string]int    `json:"slice_gpu_counts"`
	Fingerprints map[string]string `json:"config_fingerprints"`
}

func (s Store) UpdateKeys(ctx context.Context, id int64, r Report) error {
	if len(r.Keys) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(r.Keys))
	keys := make([]string, 0, len(names))
	counts := make([]*int, 0, len(names))
	prints := make([]*string, 0, len(names))
	for _, name := range names {
		keys = append(keys, r.Keys[name])
		var gpu *int
		if count := r.Counts[name]; count > 0 && count <= 4096 {
			gpu = &count
		}
		counts = append(counts, gpu)
		var fp *string
		if fingerprint, ok := r.Fingerprints[name]; ok {
			fp = &fingerprint
		}
		prints = append(prints, fp)
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO model_profiles(provider_id,model_name,calibration_key_hash,slice_gpu_count,config_fingerprint)
	SELECT $1,k.* FROM unnest($2::text[],$3::text[],$4::integer[],$5::text[]) k
	ON CONFLICT(provider_id,model_name) DO UPDATE SET calibration_key_hash=excluded.calibration_key_hash,
	slice_gpu_count=coalesce(excluded.slice_gpu_count,model_profiles.slice_gpu_count),
	config_fingerprint=CASE WHEN $6 THEN excluded.config_fingerprint ELSE model_profiles.config_fingerprint END
	WHERE model_profiles.calibration_key_hash IS DISTINCT FROM excluded.calibration_key_hash
	OR (excluded.slice_gpu_count IS NOT NULL AND model_profiles.slice_gpu_count IS DISTINCT FROM excluded.slice_gpu_count)
	OR ($6 AND model_profiles.config_fingerprint IS DISTINCT FROM excluded.config_fingerprint)`, id, pq.Array(names), pq.Array(keys), pq.Array(counts), pq.Array(prints), len(r.Fingerprints) > 0)
	return err
}

func (s Store) Load(ctx context.Context, id int64, names []string) (map[string]Profile, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT p.model_name,p.profile,p.sync_revision,p.calibration_key_hash,c.id,
	c.calibration_key_hash,c.source_provider_id,c.invalidated_at IS NOT NULL,p.config_fingerprint,
	c.profile->>'config_fingerprint',c.calibration_key->>'vllm_version',
	coalesce(n.capability,'{}'::jsonb),coalesce(n.overrides,'{}'::jsonb)
	FROM model_profiles p LEFT JOIN model_calibrations c ON c.id=p.calibration_id
	LEFT JOIN node_model_config n ON n.provider_id=p.provider_id AND n.model_name=p.model_name
	WHERE p.provider_id=$1 AND (p.profile!='{}'::jsonb OR p.sync_revision>0) AND ($2::text[] IS NULL OR p.model_name=ANY($2))`, id, pq.Array(names))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Profile{}
	for rows.Next() {
		var raw, capability, overrides []byte
		var name string
		r := Record{Provider: id}
		if err := rows.Scan(&name, &raw, &r.Revision, &r.ReportedKey, &r.Calibration, &r.LinkedKey, &r.Source, &r.Invalidated, &r.Fingerprint, &r.LinkedFingerprint, &r.LinkedVersion, &capability, &overrides); err != nil {
			return nil, err
		}
		if err := errors.Join(json.Unmarshal(raw, &r.Profile), json.Unmarshal(capability, &r.Capability), json.Unmarshal(overrides, &r.Overrides)); err != nil {
			return nil, err
		}
		out[name] = r.Effective()
	}
	return out, rows.Err()
}
