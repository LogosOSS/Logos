package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"maps"
	"slices"
	"strings"
	"time"
)

func changedProviders(ctx context.Context, tx *sql.Tx, statement, name string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, statement, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, rows.Err()
}

func forgetRestoreRecords(ctx context.Context, tx *sql.Tx, name string) error {
	// Keep sibling lanes and all unrelated fields in the same JSON record,
	// including on offline workers and on locks that are currently inactive.
	_, err := tx.ExecContext(ctx, `WITH records AS MATERIALIZED (
        SELECT provider_id,lane_id,restore_lanes FROM lane_locks
        WHERE jsonb_typeof(restore_lanes)='object' ORDER BY provider_id,lane_id FOR UPDATE
    ), gone AS (
        SELECT provider_id,lane_id,array_agg(entry.key) AS lanes
        FROM records CROSS JOIN LATERAL jsonb_each(restore_lanes) AS entry
        WHERE btrim(entry.value->'lane_config'->>'model')=$1 GROUP BY provider_id,lane_id
    ) UPDATE lane_locks l SET restore_lanes=l.restore_lanes-gone.lanes
      FROM gone WHERE l.provider_id=gone.provider_id AND l.lane_id=gone.lane_id`, name)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM lane_displacements WHERE model_name=$1 OR lane_config->>'model'=$1`, name); err != nil {
		return err
	}
	// Older nightly recovery journals replay every displaced lane after a
	// restart. Preserve their order and the rest of the benchmark's state.
	for _, field := range []string{"removed_lanes", "slept_lanes"} {
		if _, err = tx.ExecContext(ctx, `UPDATE nightly_benchmarks SET recovery=jsonb_set(recovery,ARRAY[$2::text],coalesce((
            SELECT jsonb_agg(item ORDER BY ord) FROM jsonb_array_elements(recovery->$2::text) WITH ORDINALITY AS lane(item,ord)
            WHERE item->>'model' IS DISTINCT FROM $1::text),'[]'::jsonb))
            WHERE recovery->$2::text @> jsonb_build_array(jsonb_build_object('model',$1::text))`, name, field); err != nil {
			return err
		}
	}
	return nil
}

func (p Postgres) ForgetDeletedModel(ctx context.Context, name string) ([]int64, []int64, error) {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if err = lockConfigStates(ctx, tx, 0, []string{name}); err != nil {
		return nil, nil, err
	}
	configured, err := changedProviders(ctx, tx, `DELETE FROM node_model_config WHERE model_name=$1 RETURNING provider_id`, name)
	if err != nil {
		return nil, nil, err
	}
	if err = bumpConfigurations(ctx, tx, configured); err != nil {
		return nil, nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM remote_code_rejection WHERE model_name=$1`, name); err != nil {
		return nil, nil, err
	}
	reset, err := changedProviders(ctx, tx, `UPDATE model_profiles SET profile='{}'::jsonb,base_residency_mb=NULL,loaded_vram_mb=NULL,sleeping_residual_mb=NULL,kv_budget_mb=NULL,disk_size_bytes=NULL,
        engine=NULL,tensor_parallel_size=NULL,kv_per_token_bytes=NULL,max_context_length=NULL,residency_source=NULL,last_measured_at=NULL,observed_gpu_memory_utilization=NULL,
        min_gpu_memory_utilization_to_load=NULL,measurement_count=0,calibration_id=NULL,sync_revision=sync_revision+1,updated_at=CURRENT_TIMESTAMP
        WHERE model_name=$1 RETURNING provider_id`, name)
	if err != nil {
		return nil, nil, err
	}
	if err = forgetRestoreRecords(ctx, tx, name); err != nil {
		return nil, nil, err
	}
	return configured, reset, tx.Commit()
}

func (s *session) deletedLane(lane coldLane) bool {
	model, _ := lane.Config["model"].(string)
	return s.deletedModels[strings.TrimSpace(lane.Model)] || s.deletedModels[strings.TrimSpace(model)]
}

func (s *session) filterDeleted(names []string) []string {
	if len(s.deletedModels) == 0 {
		return names
	}
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return s.deletedModels[strings.TrimSpace(name)] })
}

type deletedLane struct {
	session *session
	id      string
}

// Until the worker sees the shorter configuration it can still report the old
// model. Such a status must neither republish it nor be used to restore it.
func (r *Registry) forgetLiveModel(name string) []deletedLane {
	r.mu.Lock()
	defer r.mu.Unlock()
	var lanes []deletedLane
	delete(r.hints, name)
	delete(r.demand, name)
	maps.DeleteFunc(r.journalHolds, func(_ int64, hold JournalHold) bool { return hold.Model == name })
	maps.DeleteFunc(r.remoteNotices, func(k coldKey, _ *remoteNotice) bool { return k.model == name })
	for _, s := range r.sessions {
		if s.deletedModels == nil {
			s.deletedModels = map[string]bool{}
		}
		s.deletedModels[name] = true
		s.Capabilities = s.filterDeleted(s.Capabilities)
		s.Configured = s.filterDeleted(s.Configured)
		s.coldCache = coldCache{}
		delete(s.calibration.reserved, name)
		delete(s.calibration.pending, name)
		var live []laneTelemetry
		_ = json.Unmarshal(s.Runtime["lanes"], &live)
		for _, lane := range live {
			if lane.ID != "" && strings.TrimSpace(lane.Model) == name {
				lanes = append(lanes, deletedLane{s, lane.ID})
			}
		}
	}
	r.wakeScheduler()
	return lanes
}

func (o Operations) deleteModel(ctx context.Context, name string) ([]int64, []int64, error) {
	r := o.Registry
	r.modelUpdates.Lock()
	configured, reset, err := o.Store.ForgetDeletedModel(ctx, name)
	if err != nil {
		r.modelUpdates.Unlock()
		return nil, nil, err
	}
	lanes := r.forgetLiveModel(name)
	r.modelUpdates.Unlock()
	o.applyConfigEffects(ctx, ConfigEffects{config: configured, profiles: reset})
	for _, lane := range lanes {
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		reply, err := o.unloadExpected(call, lane.session, lane.id, name, nil)
		cancel()
		if err != nil || !reply.Success {
			log.Printf("worker %d could not stop lane %s after model deletion: %v %s", lane.session.Provider, lane.id, err, reply.Error)
		}
	}
	return configured, reset, nil
}

// A maintenance run can still hold an older snapshot even after its stored
// journal is gone. Check the command on the same session just before dispatch.
func (s *session) wouldLoadDeletedModel(action string, params map[string]any) bool {
	if len(s.deletedModels) == 0 {
		return false
	}
	deleted := func(config map[string]any) bool {
		model, _ := config["model"].(string)
		return s.deletedModels[strings.TrimSpace(model)]
	}
	switch action {
	case "add_lane":
		return deleted(params)
	case "reconfigure_lane":
		updates, _ := params["updates"].(map[string]any)
		return deleted(updates)
	case "apply_lanes":
		switch lanes := params["lanes"].(type) {
		case []map[string]any:
			return slices.ContainsFunc(lanes, deleted)
		case []any:
			return slices.ContainsFunc(lanes, func(value any) bool {
				cfg, _ := value.(map[string]any)
				return deleted(cfg)
			})
		}
	}
	return false
}
