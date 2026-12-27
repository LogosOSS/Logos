package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

type batchOwner struct {
	billing                                                     map[string]batchRequestUsage
	id, key, team, user, provider                               int
	upstream, providerObject, inputFile, execution, kind, level string
	models                                                      []string
	data                                                        object
}

const createdBatchQuery = `SELECT b.id,coalesce(b.api_key_id,0),coalesce(b.team_id,0),coalesce(b.user_id,0),
 coalesce(b.provider_id,0),b.upstream_id,coalesce(b.provider_object_id,''),coalesce(b.input_file_id,''),
 b.execution,b.kind,coalesce(b.log_level::text,''),coalesce(b.models,'[]'::jsonb),
 jsonb_build_object('status',b.status,'created_at',extract(epoch FROM b.created_at)::bigint,'output_file_id',b.output_file_id,
 'error_file_id',b.error_file_id,'total_requests',b.total_requests,'completed_requests',b.completed_requests,'failed_requests',b.failed_requests,
 'size_bytes',b.size_bytes,'filename',b.filename,'endpoint',b.endpoint,'completion_window',b.completion_window,'request_metadata',CASE WHEN b.execution='logos' THEN b.request_metadata END,
 'started_at',extract(epoch FROM b.started_at)::bigint,'finished_at',extract(epoch FROM b.finished_at)::bigint,'settled_at',b.settled_at)
 FROM batch_objects b
 WHERE b.kind=$1 AND b.upstream_id=$2`

const providerInputFileQuery = `SELECT b.id,coalesce(b.api_key_id,0),coalesce(b.team_id,0),coalesce(b.user_id,0),
 coalesce(b.provider_id,0),b.upstream_id,coalesce(b.provider_object_id,''),coalesce(b.input_file_id,''),
 b.execution,b.kind,coalesce(b.log_level::text,''),coalesce(b.models,'[]'::jsonb),
 jsonb_build_object('status',b.status,'created_at',extract(epoch FROM b.created_at)::bigint,'output_file_id',b.output_file_id,
 'error_file_id',b.error_file_id,'total_requests',b.total_requests,'completed_requests',b.completed_requests,'failed_requests',b.failed_requests,
 'size_bytes',b.size_bytes,'filename',b.filename,'endpoint',b.endpoint,'completion_window',b.completion_window,'request_metadata',CASE WHEN b.execution='logos' THEN b.request_metadata END,
 'started_at',extract(epoch FROM b.started_at)::bigint,'finished_at',extract(epoch FROM b.finished_at)::bigint,'settled_at',b.settled_at)
 FROM batch_objects b
 WHERE b.kind='file' AND b.upstream_id=$1 AND b.provider_id=$2`

const unsettledBatchesQuery = `SELECT b.id,coalesce(b.api_key_id,0),coalesce(b.team_id,0),coalesce(b.user_id,0),
 coalesce(b.provider_id,0),b.upstream_id,coalesce(b.provider_object_id,''),coalesce(b.input_file_id,''),
 b.execution,b.kind,coalesce(b.log_level::text,''),coalesce(b.models,'[]'::jsonb),
 jsonb_build_object('status',b.status,'created_at',extract(epoch FROM b.created_at)::bigint,'output_file_id',b.output_file_id,
 'error_file_id',b.error_file_id,'total_requests',b.total_requests,'completed_requests',b.completed_requests,'failed_requests',b.failed_requests,
 'size_bytes',b.size_bytes,'filename',b.filename,'endpoint',b.endpoint,'completion_window',b.completion_window,'request_metadata',CASE WHEN b.execution='logos' THEN b.request_metadata END,
 'started_at',extract(epoch FROM b.started_at)::bigint,'finished_at',extract(epoch FROM b.finished_at)::bigint,'settled_at',b.settled_at)
 FROM batch_objects b
 WHERE b.kind='batch' AND b.execution='provider' AND b.settled_at IS NULL ORDER BY b.updated_at,b.id LIMIT 50`

func scanBatchOwner(row batchRow) (batchOwner, error) {
	var b batchOwner
	var models, data []byte
	err := row.Scan(&b.id, &b.key, &b.team, &b.user, &b.provider, &b.upstream, &b.providerObject, &b.inputFile, &b.execution, &b.kind, &b.level, &models, &data)
	if err == nil {
		err = json.Unmarshal(models, &b.models)
	}
	if err == nil {
		err = json.Unmarshal(data, &b.data)
	}
	return b, err
}
func (g *Gateway) ownedBatch(ctx context.Context, k gatewayKey, kind, id string) (batchOwner, error) {
	b, err := scanBatchOwner(g.db.QueryRowContext(ctx, `SELECT b.id,coalesce(b.api_key_id,0),coalesce(b.team_id,0),coalesce(b.user_id,0),
 coalesce(b.provider_id,0),b.upstream_id,coalesce(b.provider_object_id,''),coalesce(b.input_file_id,''),
 b.execution,b.kind,coalesce(b.log_level::text,''),coalesce(b.models,'[]'::jsonb),
 jsonb_build_object('status',b.status,'created_at',extract(epoch FROM b.created_at)::bigint,'output_file_id',b.output_file_id,
 'error_file_id',b.error_file_id,'total_requests',b.total_requests,'completed_requests',b.completed_requests,'failed_requests',b.failed_requests,
 'size_bytes',b.size_bytes,'filename',b.filename,'endpoint',b.endpoint,'completion_window',b.completion_window,'request_metadata',CASE WHEN b.execution='logos' THEN b.request_metadata END,
 'started_at',extract(epoch FROM b.started_at)::bigint,'finished_at',extract(epoch FROM b.finished_at)::bigint,'settled_at',b.settled_at)
 FROM batch_objects b
 WHERE b.kind=$1 AND (($2::integer<>0 AND b.team_id=$2) OR ($2=0 AND b.team_id IS NULL AND
 (($3::integer<>0 AND b.user_id=$3) OR ($3=0 AND b.api_key_id=$4)))) AND b.upstream_id=$5`, kind, k.team, k.user, k.id, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = batchFail(404, "not_found", "No such "+kind)
	}
	return b, err
}
func batchSummary(b batchOwner) map[string]any {
	d := b.data
	result := map[string]any{"id": b.upstream, "object": b.kind, "created_at": d["created_at"], "logos_execution": b.execution}
	if b.execution == "provider" {
		result["logos_provider_id"] = b.provider
	}
	if b.kind == "file" {
		if b.execution == "logos" {
			result["bytes"] = d["size_bytes"]
			result["filename"] = d["filename"]
			purpose := jsonText(d["status"])
			if purpose == "" {
				purpose = "batch"
			}
			result["purpose"] = purpose
		}
		return result
	}
	for _, field := range []string{"status", "output_file_id", "error_file_id"} {
		result[field] = d[field]
	}
	var input any
	if b.inputFile != "" {
		input = b.inputFile
	}
	result["input_file_id"] = input
	counts := map[string]int64{}
	for _, field := range []string{"total", "completed", "failed"} {
		v, _ := strconv.ParseInt(string(d[field+"_requests"]), 10, 64)
		counts[field] = v
	}
	result["request_counts"] = counts
	if b.execution == "logos" {
		for _, n := range []string{"errors", "expires_at", "finalizing_at", "completed_at", "failed_at", "expired_at", "cancelling_at", "cancelled_at"} {
			result[n] = nil
		}
		result["in_progress_at"] = d["started_at"]
		result["endpoint"] = d["endpoint"]
		window := jsonText(d["completion_window"])
		if window == "" {
			window = "24h"
		}
		result["completion_window"] = window
		result["metadata"] = d["request_metadata"]
		status := jsonText(d["status"])
		if status == "completed" || status == "failed" || status == "expired" || status == "cancelled" {
			result[status+"_at"] = d["finished_at"]
			if status == "completed" {
				result["finalizing_at"] = d["finished_at"]
			}
		}
	}
	return result
}
func (g *Gateway) listBatch(w http.ResponseWriter, ctx context.Context, k gatewayKey, kind string) error {
	rows, err := g.db.QueryContext(ctx, `SELECT b.id,coalesce(b.api_key_id,0),coalesce(b.team_id,0),coalesce(b.user_id,0),
 coalesce(b.provider_id,0),b.upstream_id,coalesce(b.provider_object_id,''),coalesce(b.input_file_id,''),
 b.execution,b.kind,coalesce(b.log_level::text,''),coalesce(b.models,'[]'::jsonb),
 jsonb_build_object('status',b.status,'created_at',extract(epoch FROM b.created_at)::bigint,'output_file_id',b.output_file_id,
 'error_file_id',b.error_file_id,'total_requests',b.total_requests,'completed_requests',b.completed_requests,'failed_requests',b.failed_requests,
 'size_bytes',b.size_bytes,'filename',b.filename,'endpoint',b.endpoint,'completion_window',b.completion_window,'request_metadata',CASE WHEN b.execution='logos' THEN b.request_metadata END,
 'started_at',extract(epoch FROM b.started_at)::bigint,'finished_at',extract(epoch FROM b.finished_at)::bigint,'settled_at',b.settled_at)
 FROM batch_objects b
 WHERE b.kind=$1 AND (($2::integer<>0 AND b.team_id=$2) OR ($2=0 AND b.team_id IS NULL AND
 (($3::integer<>0 AND b.user_id=$3) OR ($3=0 AND b.api_key_id=$4))))
 ORDER BY b.created_at DESC,b.id DESC LIMIT 100`, kind, k.team, k.user, k.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	data := []map[string]any{}
	var first, last any
	for rows.Next() {
		owner, err := scanBatchOwner(rows)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			first = owner.upstream
		}
		last = owner.upstream
		data = append(data, batchSummary(owner))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data, "has_more": false, "first_id": first, "last_id": last})
}

type batchExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveBatchObject(ctx context.Context, db batchExecutor, b batchOwner, status string) error {
	models, err := json.Marshal(b.models)
	if err != nil {
		return err
	}
	// Local batches use request_metadata for client metadata. Provider
	// batches keep only the per-line pricing inputs until settlement.
	var metadata any
	if b.billing != nil {
		raw, err := json.Marshal(map[string]any{"billing": b.billing})
		if err != nil {
			return err
		}
		metadata = string(raw)
	}
	res, err := db.ExecContext(ctx, `INSERT INTO batch_objects(kind,upstream_id,provider_id,api_key_id,team_id,user_id,input_file_id,status,models,provider_object_id,log_level,created_at,updated_at,request_metadata)
 VALUES($1,$2,$3,nullif($4,0),nullif($5,0),nullif($6,0),nullif($7,''),nullif($8,''),nullif($9::jsonb,'null'::jsonb),nullif($10,''),nullif($11,'')::logging_enum,now(),now(),$12::jsonb)
 ON CONFLICT(kind,upstream_id) DO UPDATE SET updated_at=now(),status=coalesce(excluded.status,batch_objects.status),models=coalesce(excluded.models,batch_objects.models)
 WHERE batch_objects.provider_id=excluded.provider_id AND batch_objects.api_key_id IS NOT DISTINCT FROM excluded.api_key_id
 AND batch_objects.team_id IS NOT DISTINCT FROM excluded.team_id AND batch_objects.user_id IS NOT DISTINCT FROM excluded.user_id
 AND batch_objects.provider_object_id IS NOT DISTINCT FROM excluded.provider_object_id`, b.kind, b.upstream, b.provider, b.key, b.team, b.user, b.inputFile, status, string(models), b.providerObject, b.level, metadata)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return batchFail(502, "batch_ownership_unrecorded", "Provider object ID collides with an existing object")
	}
	return err
}
func batchResultID(provider int, id string) string {
	digest := sha256.Sum256([]byte(strconv.Itoa(provider) + ":" + id))
	return fmt.Sprintf("file-lg-%x", digest[:12])
}
func countField(raw json.RawMessage) any {
	n, err := strconv.ParseInt(string(raw), 10, 32)
	if err != nil {
		return nil
	}
	return max(n, 0)
}
func (g *Gateway) updateBatch(ctx context.Context, p batchProvider, owner batchOwner, payload object) (object, error) {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	exposed := make(object, len(payload))
	for k, v := range payload {
		exposed[k] = v
	}
	for _, field := range []string{"output_file_id", "error_file_id"} {
		id := jsonText(payload[field])
		if id == "" {
			continue
		}
		if !batchObjectID(id) {
			return nil, batchFail(502, "batch_upstream_unreachable", "Invalid result file ID")
		}
		result := batchOwner{kind: "file", key: owner.key, team: owner.team, user: owner.user, provider: p.id, upstream: batchResultID(p.id, id), providerObject: id}
		if err := saveBatchObject(ctx, tx, result, ""); err != nil {
			return nil, err
		}
		exposed[field], _ = json.Marshal(result.upstream)
	}
	counts := parseObject(payload["request_counts"])
	if counts == nil {
		counts = object{"total": payload["total_requests"], "completed": payload["completed_requests"], "failed": payload["failed_requests"]}
	}
	_, err = tx.ExecContext(ctx, `UPDATE batch_objects SET status=coalesce(nullif($2,''),status),output_file_id=coalesce(nullif($3,''),output_file_id),
 error_file_id=coalesce(nullif($4,''),error_file_id),total_requests=coalesce($5,total_requests),completed_requests=coalesce($6,completed_requests),
 failed_requests=coalesce($7,failed_requests),updated_at=now() WHERE id=$1 AND kind='batch'`, owner.id, jsonText(payload["status"]), jsonText(exposed["output_file_id"]), jsonText(exposed["error_file_id"]), countField(counts["total"]), countField(counts["completed"]), countField(counts["failed"]))
	if err != nil {
		return nil, err
	}
	return exposed, tx.Commit()
}
func (g *Gateway) registerMinted(ctx context.Context, b batchOwner, status string) error {
	var err error
	for i := 0; i < 3; i++ {
		err = saveBatchObject(ctx, g.db, b, status)
		if err == nil {
			return nil
		}
		var collision *batchError
		if errors.As(err, &collision) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(i+1) * 100 * time.Millisecond):
		}
	}
	return err
}
