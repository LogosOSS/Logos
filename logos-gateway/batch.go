package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

func (g *Gateway) serveBatch(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, arrived time.Time) bool {
	if !isBatchRoute(r.URL.Path) {
		return false
	}
	audit := &batchAudit{ResponseWriter: w}
	op, err := parseBatchRoute(r.URL.Path, r.Method)
	// Only creation requires the current admin role. Check it before
	// consuming an upload, even for an authenticated batch credential.
	if err == nil && r.Method == http.MethodPost && op.id == "" && op.resource == "batches" {
		err = g.checkBatchSubmission(r.Context(), k.id)
	}
	var body []byte
	if err == nil && r.Method == http.MethodPost && op.id == "" {
		maxBytes := int64(limit)
		if op.resource == "files" {
			maxBytes = int64(batchSetting("LOGOS_MAX_BATCH_REQUEST_BYTES", limit))
		}
		var ok bool
		body, ok = readGatewayBody(w, r, maxBytes)
		if !ok {
			return true
		}
	}
	if err == nil {
		err = g.processBatch(audit, r, k, policy, arrived, op, body)
	}
	if err != nil {
		writeBatchError(audit, err)
	}
	if auditedBatchCall(r.Method, op) {
		g.recordBatchControl(audit, k, arrived, err)
	}
	return true
}

// Listing and polling read metadata only, so they leave no request log entry.
// Uploads, creations, cancellations, deletions and content downloads do.
func auditedBatchCall(method string, op batchRoute) bool {
	return method != http.MethodGet || op.sub == "content"
}
func (g *Gateway) processBatch(w *batchAudit, r *http.Request, k gatewayKey, policy admissionPolicy, arrived time.Time, op batchRoute, body []byte) error {
	ctx := r.Context()
	if op.id == "" && r.Method == "GET" {
		w.ready = true
		return g.listBatch(w, ctx, k, op.kind())
	}
	var p batchProvider
	var owner batchOwner
	var u *batchUpload
	var uploadCatalog map[string]batchModel
	var err error
	out := []byte(nil)
	media := ""
	switch {
	case op.id == "" && op.resource == "files":
		u, err = readUpload(body, r.Header.Get("Content-Type"))
		if err != nil {
			return err
		}
		u.models, err = w.inspectUpload(u.content, k.level)
		if err != nil {
			return err
		}
		ds, err := g.batchModels(ctx, k)
		if err != nil {
			return err
		}
		target, err := selectBatchTarget(ctx, g, k, r.Header, u.models, ds)
		if err != nil {
			return err
		}
		pid := 0
		if target != nil {
			pid = target.id
		}
		uploadCatalog = batchCatalog(ds, pid)
		u.content, err = rewriteBatch(u.content, uploadCatalog, target != nil && strings.EqualFold(target.kind, "azure"))
		if err != nil {
			return err
		}
		w.upload(u, pid, uploadCatalog)
		if target == nil {
			return g.handleCloudQueue(w, r, k, policy, arrived, op, nil, u, body)
		}
		p = *target
		if f := g.admission.checkProviderCap(ctx, p.id); f != nil {
			return batchFail(f.status, "provider_spend_limit", f.message)
		}
		out, media, err = batchMultipart(u)
		if err != nil {
			return err
		}
	case op.id == "" && op.resource == "batches":
		fields := parseObject(body)
		input := batchText(fields["input_file_id"])
		if input == "" {
			return batchFail(400, "invalid_request_error", "A batch needs an input_file_id")
		}
		owner, err = g.ownedBatch(ctx, k, "file", input)
		if err != nil {
			return err
		}
		if owner.execution == "logos" {
			if providerRequired(r.Header) {
				return batchFail(400, "model_not_available_for_batch", "Provider execution requires a provider-hosted input file")
			}
			w.ready = true
			w.summary = body
			return g.handleCloudQueue(w, r, k, policy, arrived, op, &owner, nil, body)
		}
		p, err = g.batchGrant(ctx, k.id, owner.provider)
		if errors.Is(err, sql.ErrNoRows) {
			return batchFail(403, "batch_provider_not_authorized", "The file's provider is no longer permitted")
		}
		if err != nil {
			return err
		}
		budget := policy
		budget.rpm, budget.tpm = 0, 0
		if _, f := g.admission.check(ctx, k, budget, deployment{provider: p.id}, 0); f != nil {
			return batchFail(f.status, "budget_exceeded", f.message)
		}
		ds, err := g.batchModels(ctx, k)
		if err != nil {
			return err
		}
		endpoint := batchPath(batchText(fields["endpoint"]))
		if !supportedBatchEndpoint(endpoint) {
			return batchFail(400, "unsupported_batch_endpoint", "Unsupported batch endpoint")
		}
		if err = verifyBatchInput(ctx, g, p, &owner, ds, endpoint); err != nil {
			return err
		}
		w.summary = body
		fields["endpoint"], _ = json.Marshal(batchEndpointPath(endpoint, strings.EqualFold(p.kind, "azure")))
		out, err = json.Marshal(fields)
		if err != nil {
			return err
		}
		media = "application/json"
	default:
		owner, err = g.ownedBatch(ctx, k, op.kind(), op.id)
		if err != nil {
			return err
		}
		if owner.execution == "logos" {
			w.ready = true
			return g.handleCloudQueue(w, r, k, policy, arrived, op, &owner, nil, body)
		}
		if r.Method == "DELETE" || op.sub == "cancel" {
			p, err = g.batchProvider(ctx, owner.provider)
		} else {
			p, err = g.batchGrant(ctx, k.id, owner.provider)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return batchFail(403, "provider_not_permitted", "This provider is no longer permitted")
		}
		if err != nil {
			return err
		}
	}
	w.ready = true
	w.provider = p.id
	remoteID := op.id
	if owner.providerObject != "" && remoteID != "" {
		remoteID = owner.providerObject
	}
	resp, err := g.batchCall(ctx, p, r.Method, op.resource, remoteID, op.sub, r.URL.RawQuery, out, media)
	if err != nil {
		return err
	}
	if op.sub == "content" {
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, err = io.Copy(w, resp.Body)
		if err != nil {
			log.Printf("batch file transfer interrupted: %T", err)
		}
		return nil
	}
	raw, err := readBatchResponse(resp, 4<<20)
	if err != nil {
		return err
	}
	payload := parseObject(raw)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if u != nil && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) {
			if reason := refusalReason(payload); reason != "" {
				g.learnBatchRefusal(ctx, p, batchOwner{models: u.models}, reason)
				if !providerRequired(r.Header) {
					// Use the original model names, before the Azure deployment rewrite.
					original, err := readUpload(body, r.Header.Get("Content-Type"))
					if err != nil {
						return err
					}
					original.models = u.models
					w.upload(original, 0, uploadCatalog)
					return g.handleCloudQueue(w, r, k, policy, arrived, op, nil, original, body)
				}
			}
		}
		if op.id == "" && op.resource == "batches" {
			if reason := refusalReason(payload); reason != "" {
				recovered, e := g.recoverBatchRefusal(w, r, k, policy, arrived, p, owner, reason, body)
				if recovered {
					return e
				}
			}
		}
		if json.Valid(raw) {
			return sendBatchJSON(w, resp.StatusCode, raw)
		}
		return batchFail(resp.StatusCode, "upstream_error", "Batch provider rejected the operation")
	}
	if payload == nil {
		return batchFail(502, "batch_upstream_unreachable", "Batch provider returned a non-object response")
	}
	if op.id == "" {
		id := batchText(payload["id"])
		if !batchObjectID(id) {
			return batchFail(502, "batch_ownership_unrecorded", "Provider response is missing a valid object ID")
		}
		b := batchOwner{kind: op.kind(), upstream: id, provider: p.id, key: k.id, team: k.team, user: k.user}
		if u != nil {
			b.models = u.models
		} else {
			b.inputFile = owner.upstream
			b.billing = owner.billing
			b.level = batchConsent(r.Header)
		}
		// A client disconnect must not leave an upstream object without an owner.
		commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := g.registerMinted(commit, b, batchText(payload["status"])); err != nil {
			g.undoMinted(commit, p, op, id, err)
			return batchFail(502, "batch_ownership_unrecorded", "Could not record ownership of the provider object")
		}
	} else if op.resource == "batches" {
		g.learnFailedPoll(ctx, p, owner, payload)
		exposed, err := g.updateBatch(ctx, p, owner, payload)
		if err != nil {
			return err
		}
		if terminalBatch(batchText(payload["status"])) {
			go func(upstream object) {
				if err := g.settleBatch(context.WithoutCancel(ctx), p, owner, upstream); err != nil {
					log.Printf("batch settlement will retry: %T", err)
				}
			}(payload)
		}
		payload = exposed
	} else {
		if r.Method == "DELETE" {
			_, err = g.db.ExecContext(ctx, "DELETE FROM batch_objects WHERE id=$1", owner.id)
			if err != nil {
				return err
			}
		}
		if owner.providerObject != "" {
			payload["id"], _ = json.Marshal(owner.upstream)
		}
	}
	payload["logos_execution"] = json.RawMessage(`"provider"`)
	raw, err = json.Marshal(payload)
	if err != nil {
		return err
	}
	return sendBatchJSON(w, resp.StatusCode, raw)
}

func verifyBatchInput(ctx context.Context, g *Gateway, p batchProvider, b *batchOwner, ds []batchModel, endpoint string) error {
	catalog := batchCatalog(ds, p.id)
	if err := permitBatch(b.models, catalog); err != nil {
		return err
	}
	// Historical files can omit their model list or use Azure deployment names.
	// Re-read every line before spending against a shared provider credential.
	raw, err := g.batchContent(ctx, p, b.upstream)
	if err != nil {
		return err
	}
	byDeployment := make(map[string]batchModel, len(catalog))
	for n, m := range catalog {
		byDeployment[n] = m
		if m.azureName != "" {
			byDeployment[strings.ToLower(m.azureName)] = m
		}
	}
	b.billing = make(map[string]batchRequestUsage)
	_, err = inspectBatchLines(raw, func(line, body object, name, path string) error {
		if err := validateBatchLine(line, path, endpoint); err != nil {
			return err
		}
		if _, ok := byDeployment[strings.ToLower(name)]; !ok {
			return batchFail(403, "model_not_permitted", "The input file requests a model this key may no longer run")
		}
		id := batchText(line["custom_id"])
		if strings.ContainsRune(id, 0) {
			return batchFail(400, "invalid_batch_line", "A custom_id cannot contain a null character")
		}
		meta := batchRequestMetadata(line)
		if err := permitBatch(meta.ImageModels, catalog); err != nil {
			return err
		}
		b.billing[id] = meta
		return nil
	})
	return err
}
func batchMultipart(u *batchUpload) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("purpose", "batch"); err != nil {
		return nil, "", err
	}
	if u.metadata != "" {
		if err := mw.WriteField("metadata", u.metadata); err != nil {
			return nil, "", err
		}
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": u.filename}))
	media := u.media
	if media == "" {
		media = "application/octet-stream"
	}
	h.Set("Content-Type", media)
	file, err := mw.CreatePart(h)
	if err != nil {
		return nil, "", err
	}
	if _, err = file.Write(u.content); err != nil {
		return nil, "", err
	}
	if err = mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}
func batchConsent(h http.Header) string {
	for _, key := range []string{"logos-logging", "logos_logging"} {
		if strings.TrimSpace(h.Get(key)) != "" {
			return effectiveLogLevel(h, "BILLING")
		}
	}
	return ""
}
func sendBatchJSON(w http.ResponseWriter, status int, data []byte) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	return nil
}
func (g *Gateway) undoMinted(ctx context.Context, p batchProvider, op batchRoute, id string, registerErr error) {
	// Provider records can share storage, and a failed INSERT can hide a
	// collision. Protect the actual remote ID, including aliased results.
	// Only resolve a known collision while its original row still exists.
	var collision *batchError
	var safe bool
	err := g.db.QueryRowContext(ctx, `SELECT
	 (NOT $3::boolean OR EXISTS (SELECT FROM batch_objects WHERE kind=$1 AND upstream_id=$2))
	 AND NOT EXISTS (SELECT FROM batch_objects WHERE kind=$1 AND execution<>'logos'
	     AND coalesce(nullif(provider_object_id,''),upstream_id)=$2)`,
		op.kind(), id, errors.As(registerErr, &collision)).Scan(&safe)
	if err != nil || !safe {
		return
	}
	method, sub := "DELETE", ""
	if op.resource == "batches" {
		method, sub = "POST", "cancel"
	}
	resp, err := g.batchCall(ctx, p, method, op.resource, id, sub, "", nil, "")
	if err == nil {
		resp.Body.Close()
	}
}
func terminalBatch(status string) bool {
	switch status {
	case "completed", "failed", "expired", "cancelled":
		return true
	}
	return false
}
