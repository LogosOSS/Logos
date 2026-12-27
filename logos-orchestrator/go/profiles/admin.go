package profiles

import (
	"context"

	"github.com/lib/pq"
)

type Affected struct {
	Provider int64  `json:"provider_id"`
	Model    string `json:"model_name"`
}

// Invalidate updates the snapshot and every linked node in one statement.
// A second invalidation leaves the original reason, revisions and links intact.
func (s Store) Invalidate(ctx context.Context, id int64, reason string) ([]Affected, error) {
	rs := []rune(reason)
	if len(rs) > 1000 {
		reason = string(rs[:1000])
	}
	rows, err := s.DB.QueryContext(ctx, `WITH marked AS (
        UPDATE model_calibrations SET invalidated_at=CURRENT_TIMESTAMP,invalidation_reason=$2
        WHERE id=$1 AND invalidated_at IS NULL RETURNING id)
        UPDATE model_profiles SET profile=profile-$3::text[],base_residency_mb=NULL,loaded_vram_mb=NULL,
        sleeping_residual_mb=NULL,kv_budget_mb=NULL,engine=NULL,tensor_parallel_size=NULL,residency_source=NULL,last_measured_at=NULL,
        calibration_id=NULL,sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP FROM marked
        WHERE calibration_id=marked.id RETURNING provider_id,model_name`, id, reason, pq.Array(measuredFields))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Affected{}
	for rows.Next() {
		var affected Affected
		if err = rows.Scan(&affected.Provider, &affected.Model); err != nil {
			return nil, err
		}
		out = append(out, affected)
	}
	return out, rows.Err()
}
