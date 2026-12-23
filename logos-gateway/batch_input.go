package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type batchRoute struct{ resource, id, sub string }

func supportedBatchEndpoint(endpoint string) bool {
	switch endpoint {
	case "chat/completions", "responses", "embeddings", "images/generations":
		return true
	}
	return false
}

func validateBatchLine(line object, path, endpoint string) error {
	if !strings.EqualFold(batchText(line["method"]), http.MethodPost) || path != endpoint {
		return batchFail(400, "invalid_batch_line", "Every batch line must POST to the batch endpoint")
	}
	return nil
}

func batchEndpointPath(endpoint string, azure bool) string {
	if azure {
		return "/" + endpoint
	}
	return "/v1/" + endpoint
}

func batchPath(path string) string {
	return strings.TrimPrefix(batchRoutePath(path), "v2/")
}

// Batch management is exposed only through the OpenAI-compatible routes.
func batchRoutePath(path string) string {
	path = strings.Trim(path, "/")
	for _, prefix := range []string{"jobs/", "openai/", "v1/"} {
		path = strings.TrimPrefix(path, prefix)
	}
	return path
}
func isBatchRoute(path string) bool {
	seg, _, _ := strings.Cut(batchRoutePath(path), "/")
	return seg == "files" || seg == "batches"
}
func parseBatchRoute(path, method string) (batchRoute, error) {
	p := strings.Split(batchRoutePath(path), "/")
	op := batchRoute{resource: p[0]}
	if len(p) > 3 || (op.resource != "files" && op.resource != "batches") {
		return op, batchFail(404, "unknown_batch_route", "Unknown batch route")
	}
	if len(p) > 1 {
		op.id = p[1]
		if !batchObjectID(op.id) {
			return op, batchFail(404, "unknown_batch_route", "Invalid batch object ID")
		}
	}
	if len(p) == 3 {
		op.sub = p[2]
		if !(op.resource == "files" && op.sub == "content" || op.resource == "batches" && op.sub == "cancel") {
			return op, batchFail(404, "unknown_batch_route", "Unknown batch operation")
		}
	}
	valid := op.id == "" && (method == "GET" || method == "POST") || op.id != "" && (method == "GET" && (op.sub == "" || op.sub == "content") || method == "DELETE" && op.resource == "files" && op.sub == "" || method == "POST" && op.sub == "cancel")
	if !valid {
		return op, batchFail(405, "invalid_request_error", "Method not allowed for this batch operation")
	}
	return op, nil
}
func (op batchRoute) kind() string {
	if op.resource == "files" {
		return "file"
	}
	return "batch"
}

type batchUpload struct {
	content                   []byte
	filename, metadata, media string
	models                    []string
}

// Multipart distinguishes an explicitly empty filename from a text field.
// Keep unnamed files subject to the same size and single-file checks.
func batchFilename(part *multipart.Part) string {
	if name := part.FileName(); name != "" {
		return name
	}
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	if _, present := params["filename"]; err == nil && present {
		return "batch.jsonl"
	}
	return ""
}

func readUpload(raw []byte, mediaType string) (*batchUpload, error) {
	mt, params, err := mime.ParseMediaType(mediaType)
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, batchFail(415, "invalid_request_error", "Batch uploads require multipart/form-data")
	}
	if len(raw) > batchSetting("LOGOS_MAX_BATCH_REQUEST_BYTES", 51<<20) {
		return nil, batchFail(413, "batch_file_too_large", "Batch request exceeds the upload limit")
	}
	u := new(batchUpload)
	fields := 0
	purpose := ""
	parts := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
	for {
		part, err := parts.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, batchFail(400, "invalid_request_error", "Invalid multipart input")
		}
		if name := batchFilename(part); name != "" {
			if u.filename != "" || part.FormName() != "file" {
				return nil, batchFail(400, "invalid_request_error", "Batch uploads accept one file part named file")
			}
			u.filename = name
			u.media = part.Header.Get("Content-Type")
			n := int64(batchSetting("LOGOS_MAX_BATCH_FILE_BYTES", 50<<20))
			u.content, err = io.ReadAll(io.LimitReader(part, n+1))
			if err != nil {
				return nil, batchFail(400, "invalid_request_error", "Invalid multipart input")
			}
			if int64(len(u.content)) > n {
				return nil, batchFail(413, "batch_file_too_large", "Batch file exceeds the upload limit")
			}
		} else {
			fields++
			if fields > 8 {
				return nil, batchFail(400, "invalid_request_error", "Too many batch form fields")
			}
			v, err := io.ReadAll(io.LimitReader(part, (1<<20)+1))
			if err != nil {
				return nil, batchFail(400, "invalid_request_error", "Invalid multipart input")
			}
			if len(v) > 1<<20 {
				return nil, batchFail(400, "invalid_request_error", "Batch form field exceeds the limit")
			}
			switch part.FormName() {
			case "purpose":
				purpose = strings.TrimSpace(string(v))
			case "metadata":
				u.metadata = string(v)
			}
		}
		part.Close()
	}
	if u.filename == "" || purpose != "batch" {
		return nil, batchFail(400, "invalid_request_error", "A file and purpose=batch are required")
	}
	return u, nil
}
func batchText(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }

type batchModel struct {
	id, provider    int
	name, azureName string
	eligible        sql.NullBool
}

func (g *Gateway) batchModels(ctx context.Context, k gatewayKey) ([]batchModel, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT m.id,ed.provider_id,m.name,coalesce(be.batch_deployment,''),be.eligible
 FROM allowed_key_model_deployments ed JOIN models m ON m.id=ed.model_id
 LEFT JOIN provider_model_batch_eligibility be ON be.model_id=m.id AND be.provider_id=ed.provider_id
 AND (be.source='probe' OR be.checked_at > now()-make_interval(days => $2))
 WHERE ed.api_key_id=$1 ORDER BY m.name,ed.provider_id`, k.id, batchSetting("LOGOS_BATCH_MODEL_ELIGIBILITY_TTL_DAYS", 90))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ds []batchModel
	for rows.Next() {
		var d batchModel
		if err := rows.Scan(&d.id, &d.provider, &d.name, &d.azureName, &d.eligible); err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return ds, rows.Err()
}

var errBatchCustomID = batchFail(400, "invalid_batch_line", "A custom_id cannot contain a null character")

func inspectBatchLines(content []byte, apply func(object, object, string, string) error) ([]string, error) {
	return inspectBatchLinesWithLimit(content, 0, apply)
}

func inspectBatchLinesWithLimit(content []byte, maxLines int, apply func(object, object, string, string) error) ([]string, error) {
	if maxLines <= 0 {
		maxLines = batchSetting("LOGOS_MAX_BATCH_REQUESTS", 50000)
	}

	names := make(map[string]bool)
	seen := make(map[string]bool)
	invalidID := false

	for raw := range bytes.SplitSeq(content, []byte{'\n'}) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		line := parseObject(raw)
		body := parseObject(line["body"])
		name := batchText(body["model"])
		id := batchText(line["custom_id"])
		if seen[id] {
			return nil, batchFail(400, "invalid_batch_line", fmt.Sprintf("Repeated custom_id %.128q", id))
		}
		if line == nil || body == nil || id == "" || name == "" {
			return nil, batchFail(400, "invalid_batch_line", "A batch line needs a unique custom_id, body and model")
		}
		if len(seen) >= maxLines {
			return nil, batchFail(400, "batch_file_too_many_requests", "Batch input exceeds the request line limit")
		}
		if ref := statefulReference(body); ref != "" {
			return nil, batchFail(400, "invalid_batch_line", "Batch inputs cannot reference provider-side state")
		}
		endpoint := batchPath(batchText(line["url"]))
		if !supportedBatchEndpoint(endpoint) {
			return nil, batchFail(400, "unsupported_batch_endpoint", "Unsupported operation in batch input")
		}
		seen[id] = true
		// Checkpoint keys are PostgreSQL text. Reject the entire file, but
		// keep collecting valid IDs in order for recovery of earlier results.
		if strings.ContainsRune(id, 0) {
			invalidID = true
			continue
		}
		names[strings.ToLower(name)] = true
		for _, image := range imageModels(body) {
			names[strings.ToLower(image)] = true
		}
		if apply != nil {
			if err := apply(line, body, name, endpoint); err != nil {
				return nil, err
			}
		}
	}
	if invalidID {
		return nil, errBatchCustomID
	}
	if len(seen) == 0 {
		return nil, batchFail(400, "empty_batch_file", "The batch input file holds no request lines")
	}
	keys := make([]string, 0, len(names))
	for name := range names {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return keys, nil
}
func batchCatalog(ds []batchModel, provider int) map[string]batchModel {
	names := map[string]batchModel{}
	for _, d := range ds {
		if provider > 0 && d.provider != provider {
			continue
		}
		n := strings.ToLower(d.name)
		if _, present := names[n]; !present {
			names[n] = d
		}
	}
	return names
}
func permitBatch(names []string, catalog map[string]batchModel) error {
	for _, n := range names {
		if _, ok := catalog[strings.ToLower(n)]; !ok {
			return batchFail(403, "model_not_permitted", fmt.Sprintf("This key may not run model %q on the selected provider", n))
		}
	}
	return nil
}
func selectBatchTarget(ctx context.Context, g *Gateway, k gatewayKey, h http.Header, models []string, ds []batchModel) (*batchProvider, error) {
	if err := permitBatch(models, batchCatalog(ds, 0)); err != nil {
		return nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(h.Get("X-Logos-Batch-Execution")))
	pin := strings.TrimSpace(h.Get("X-Logos-Provider"))
	switch mode {
	case "logos":
		return nil, nil
	case "provider", "auto", "":
	default:
		return nil, batchFail(400, "invalid_request_error", "Batch execution must be auto, provider or logos")
	}
	ps, err := g.batchCandidates(ctx, k.id)
	if err != nil {
		return nil, err
	}
	var candidates []batchProvider
	for _, p := range ps {
		if g.batchCapable(ctx, p) {
			candidates = append(candidates, p)
		}
	}
	return chooseBatchProvider(candidates, pin, mode, models, ds)
}

func chooseBatchProvider(candidates []batchProvider, pin, mode string, models []string, ds []batchModel) (*batchProvider, error) {
	if len(candidates) == 0 {
		if mode == "provider" || pin != "" {
			return nil, batchFail(501, "batch_api_not_supported", "No permitted provider serves the Batch API")
		}
		return nil, nil
	}
	p := candidates[0]
	if pin != "" {
		found := false
		for _, candidate := range candidates {
			if strconv.Itoa(candidate.id) == pin || strings.EqualFold(candidate.name, pin) {
				p = candidate
				found = true
				break
			}
		}
		if !found {
			return nil, batchFail(403, "batch_provider_not_authorized", "The requested batch provider is not permitted")
		}
	} else if len(candidates) > 1 {
		return nil, batchFail(400, "multiple_batch_providers", "Select a batch provider with X-Logos-Provider")
	}
	catalog := batchCatalog(ds, p.id)
	azure := strings.EqualFold(p.kind, "azure")
	works := !azure || len(models) == 1
	for _, name := range models {
		m, ok := catalog[name]
		if !ok || m.eligible.Valid && !m.eligible.Bool || azure && (!m.eligible.Bool || m.azureName == "") {
			works = false
		}
	}
	if !works {
		if mode == "provider" || pin != "" {
			return nil, batchFail(400, "model_not_available_for_batch", "Selected provider cannot batch the named models")
		}
		return nil, nil
	}
	return &p, nil
}
func rewriteBatch(content []byte, models map[string]batchModel, azure bool) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	_, err := inspectBatchLines(content, func(line, body object, name, endpoint string) error {
		m, ok := models[strings.ToLower(name)]
		if !ok {
			return batchFail(403, "model_not_permitted", fmt.Sprintf("Batch model %.128q is not permitted", name))
		}
		target := m.name
		if azure {
			target = m.azureName
		}
		body["model"], _ = json.Marshal(target)
		line["body"], _ = json.Marshal(body)
		line["url"], _ = json.Marshal(batchEndpointPath(endpoint, azure))
		return enc.Encode(line)
	})
	return out.Bytes(), err
}
