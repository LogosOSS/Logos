package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

func queueID(prefix string) string {
	var id [16]byte
	rand.Read(id[:])
	return prefix + "-lg-" + hex.EncodeToString(id[:])
}

func storeQueueFile(ctx context.Context, tx *sql.Tx, k gatewayKey, publicID, filename, purpose string, content []byte, models []string) error {
	names, err := json.Marshal(models)
	if err != nil {
		return err
	}
	var row int
	err = tx.QueryRowContext(ctx, `INSERT INTO batch_objects(kind,upstream_id,execution,api_key_id,team_id,user_id,filename,size_bytes,status,models)
 VALUES('file',$1,'logos',nullif($2,0),nullif($3,0),nullif($4,0),$5,$6,$7,nullif($8::jsonb,'null'::jsonb)) RETURNING id`, publicID, k.id, k.team, k.user, filename, len(content), purpose, string(names)).Scan(&row)
	if err != nil {
		return err
	}
	if content == nil {
		content = []byte{}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO batch_file_contents(batch_object_id,content) VALUES($1,$2)`, row, content)
	return err
}

func (g *Gateway) handleCloudQueue(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, arrived time.Time, op batchRoute, owner *batchOwner, upload *batchUpload, body []byte) error {
	ctx := r.Context()
	if op.id == "" {
		return g.createQueueObjects(w, r, k, policy, upload, owner, body, op.resource == "batches")
	}
	if op.sub == "content" {
		if batchText(owner.data["status"]) == "batch_output" && batchText(owner.data["endpoint"]) == "/v1/images/generations" {
			return g.streamImageResults(ctx, w, *owner)
		}
		var content []byte
		err := g.db.QueryRowContext(ctx, "SELECT content FROM batch_file_contents WHERE batch_object_id=$1", owner.id).Scan(&content)
		if errors.Is(err, sql.ErrNoRows) {
			return batchFail(404, "not_found", "No content for this file")
		}
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/jsonl")
		_, err = w.Write(content)
		return err
	}
	if r.Method == http.MethodDelete {
		return g.deleteQueueFile(w, ctx, *owner)
	}
	if op.sub == "cancel" {
		_, err := g.db.ExecContext(ctx, `UPDATE batch_objects SET status='cancelling',cancel_requested=TRUE,updated_at=now()
   WHERE id=$1 AND status IN ('validating','in_progress')`, owner.id)
		if err != nil {
			return err
		}
		fresh, err := g.ownedBatch(ctx, k, "batch", op.id)
		if err != nil {
			return err
		}
		owner = &fresh
	}
	return queueJSON(w, batchSummary(*owner))
}

func (g *Gateway) streamImageResults(ctx context.Context, w http.ResponseWriter, file batchOwner) error {
	// Older image outputs have no order index. They retain their stable ID order.
	rows, err := g.db.QueryContext(ctx, `SELECT r.row::text || chr(10)
		FROM batch_line_results r
		LEFT JOIN jsonb_array_elements_text(
			(SELECT convert_from(content,'UTF8')::jsonb FROM batch_file_contents WHERE batch_object_id=$1)
		) WITH ORDINALITY AS input(custom_id,position) ON input.custom_id=r.custom_id
		WHERE r.batch_object_id=$1 ORDER BY input.position, r.custom_id`, file.id)
	if err != nil {
		return err
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "application/jsonl")
	w.Header().Set("Content-Length", string(file.data["size_bytes"]))
	for rows.Next() {
		var line sql.RawBytes
		if err := rows.Scan(&line); err != nil {
			return err
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
	}
	return rows.Err()
}

func queueJSON(w http.ResponseWriter, value any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(value)
}

func (g *Gateway) deleteQueueFile(w http.ResponseWriter, ctx context.Context, file batchOwner) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int
	// Creation takes a shared lock on this same file until its batch is visible.
	err = tx.QueryRowContext(ctx, "SELECT id FROM batch_objects WHERE id=$1 FOR UPDATE", file.id).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return batchFail(404, "not_found", "No such file")
	}
	if err != nil {
		return err
	}
	var used bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM batch_objects WHERE kind='batch' AND input_file_id=$1
 AND status NOT IN ('completed','expired','cancelled','failed'))`, file.upstream).Scan(&used)
	if err != nil {
		return err
	}
	if used {
		return batchFail(409, "batch_input_file_in_use", "An unfinished batch is using this file")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM batch_objects WHERE id=$1", id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return queueJSON(w, map[string]any{"id": file.upstream, "object": "file", "deleted": true})
}

func (g *Gateway) rerunCloudQueue(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, arrived time.Time, upload *batchUpload, creationBody []byte) error {
	return g.createQueueObjects(w, r, k, policy, upload, nil, creationBody, true)
}

func validateQueueInput(content []byte, fields object, catalog map[string]batchModel) (string, int, error) {
	endpoint := batchPath(batchText(fields["endpoint"]))
	if endpoint == "" {
		return "", 0, batchFail(400, "invalid_request_error", "A batch needs an endpoint")
	}
	if !supportedBatchEndpoint(endpoint) {
		return "", 0, batchFail(400, "unsupported_batch_endpoint", "Unsupported batch endpoint")
	}
	if batchText(fields["completion_window"]) != "24h" {
		return "", 0, batchFail(400, "invalid_request_error", "completion_window must be 24h")
	}
	count := 0
	models, err := inspectBatchLines(content, func(line, fields object, model, path string) error {
		count++
		return validateBatchLine(line, path, endpoint)
	})
	if err != nil {
		return "", 0, err
	}
	if err = permitBatch(models, catalog); err != nil {
		return "", 0, err
	}
	return endpoint, count, nil
}

func (g *Gateway) createQueueObjects(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, upload *batchUpload, owner *batchOwner, body []byte, createBatch bool) error {
	ctx := r.Context()
	if createBatch {
		// Per-provider and team admission happens once the line has a deployment.
		budget := policy
		budget.rpm, budget.tpm = 0, 0
		personal := k
		personal.team = 0
		if _, f := g.admission.check(ctx, personal, budget, deployment{}, 0); f != nil {
			return batchFail(f.status, "budget_exceeded", f.message)
		}
	}
	var catalog map[string]batchModel
	if createBatch {
		ds, err := g.batchModels(ctx, k)
		if err != nil {
			return err
		}
		catalog = batchCatalog(ds, 0)
	}
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	kind := "file"
	var publicID string
	var content []byte
	if upload != nil {
		publicID = queueID("file")
		content = upload.content
		if err = storeQueueFile(ctx, tx, k, publicID, upload.filename, "batch", content, upload.models); err != nil {
			return err
		}
	} else {
		publicID = owner.upstream
		err = tx.QueryRowContext(ctx, `SELECT f.content FROM batch_file_contents f JOIN batch_objects b ON b.id=f.batch_object_id WHERE b.id=$1 FOR SHARE OF b`, owner.id).Scan(&content)
		if errors.Is(err, sql.ErrNoRows) {
			return batchFail(404, "not_found", "No such input file")
		}
		if err != nil {
			return err
		}
	}
	if createBatch {
		fields := parseObject(body)
		endpoint, count, err := validateQueueInput(content, fields, catalog)
		if err != nil {
			return err
		}
		input := publicID
		publicID = queueID("batch")
		kind = "batch"
		var metadata any
		if parseObject(fields["metadata"]) != nil {
			metadata = string(fields["metadata"])
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO batch_objects(kind,execution,upstream_id,input_file_id,api_key_id,team_id,user_id,endpoint,completion_window,request_metadata,total_requests,status,log_level)
   VALUES('batch','logos',$1,$2,$3,nullif($4,0),nullif($5,0),$6,'24h',$7::jsonb,$8,'validating',nullif($9,'')::logging_enum)`,
			publicID, input, k.id, k.team, k.user, "/v1/"+endpoint, metadata, count, batchConsent(r.Header))
		if err != nil {
			return err
		}
	}
	created, err := scanBatchOwner(tx.QueryRowContext(ctx, createdBatchQuery, kind, publicID))
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return queueJSON(w, batchSummary(created))
}
