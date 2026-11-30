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
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type jobRuntime struct {
	life    context.Context
	slots   chan struct{}
	timeout time.Duration
}
type cloudJobKey struct{}

func (g *Gateway) startJobs(ctx context.Context) {
	g.jobs = jobRuntime{ctx, make(chan struct{}, batchSetting("LOGOS_GATEWAY_MAX_ASYNC_JOBS", 16)), time.Duration(batchSetting("LOGOS_GATEWAY_ASYNC_TIMEOUT_MS", 1800000)) * time.Millisecond}
	// An interrupted request may have reached the provider. End its job without
	// submitting the paid work a second time. A live job has a bounded deadline.
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			_, err := g.db.ExecContext(ctx, `UPDATE jobs SET status='failed',error_message='Gateway job interrupted',updated_at=now()
    WHERE status='running' AND request_payload ? 'gateway_expires_at' AND (request_payload->>'gateway_expires_at')::timestamptz < now()-interval '1 minute'`)
			if err != nil && ctx.Err() == nil {
				log.Printf("expire asynchronous jobs: %v", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (g *Gateway) handleJob(w http.ResponseWriter, r *http.Request, k gatewayKey, body []byte) bool {
	path, ok := strings.CutPrefix(r.URL.Path, "/jobs/")
	if !ok {
		return false
	}
	if r.Method == http.MethodGet && !strings.Contains(path, "/") {
		id, err := strconv.Atoi(path)
		if err != nil || id < 1 {
			reject(w, "Job not found", 404)
		} else {
			g.jobStatus(w, r, k, id)
		}
		return true
	}
	endpoint := "/" + path
	op := cloudOperation(endpoint, r.Method)
	if op == "" {
		reject(w, "Not found", 404)
		return true
	}
	fields, err := inferenceFields(r.Header.Get("Content-Type"), body)
	if err != nil || fields == nil {
		reject(w, "Invalid job request", 400)
		return true
	}
	model := strings.TrimSpace(jsonText(fields["model"]))
	if model == "" || orchestratorModel(model) {
		g.proxyLocal(w, r)
		return true
	}
	d, f := g.namedDeployment(r.Context(), k, r.Header, model, op)
	if f != nil {
		reject(w, f.message, f.status)
		return true
	}
	if !d.direct() {
		g.proxySelectedLocal(w, r, d)
		return true
	}
	if ref := statefulReference(fields); ref != "" {
		reject(w, "Job cannot reference provider-side state", 400)
		return true
	}
	if err := g.submitCloudJob(w, r, k, d, endpoint, fields, body); err != nil {
		log.Printf("submit asynchronous job: %T", err)
		reject(w, "Could not create job", 503)
	}
	return true
}

func (g *Gateway) submitCloudJob(w http.ResponseWriter, r *http.Request, k gatewayKey, d deployment, path string, fields object, body []byte) error {
	select {
	case g.jobs.slots <- struct{}{}:
	default:
		reject(w, "Asynchronous job capacity exhausted", 503)
		return nil
	}
	var launched bool
	defer func() {
		if !launched {
			<-g.jobs.slots
		}
	}()
	headers := r.Header.Clone()
	storedHeaders := map[string]string{}
	for name := range headers {
		v := headers.Get(name)
		for _, s := range []string{"authorization", "key", "cookie", "secret", "token"} {
			if strings.Contains(strings.ToLower(name), s) {
				v = "[REDACTED]"
				break
			}
		}
		storedHeaders[name] = v
	}
	expires := time.Now().Add(g.jobs.timeout)
	snapshot, err := jobSnapshot(headers.Get("Content-Type"), body, fields)
	if err != nil {
		return err
	}
	record, err := json.Marshal(map[string]any{"path": strings.TrimPrefix(normalizedPath(path), "/"), "method": "POST",
		"headers": storedHeaders, "body": snapshot, "api_key_id": k.id, "team_id": k.team, "user_id": k.user, "environment": k.environment,
		"gateway_expires_at": expires.UTC()})
	if err != nil {
		return err
	}
	var id int
	err = g.db.QueryRowContext(r.Context(), `INSERT INTO jobs(status,request_payload,api_key_id,team_id,user_id,environment)
 VALUES ('running',$1::jsonb,$2,nullif($3,0),nullif($4,0),$5) RETURNING id`, string(record), k.id, k.team, k.user, k.environment).Scan(&id)
	if err != nil {
		return err
	}
	headers.Set("X-Logos-Provider", strconv.Itoa(d.provider))
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	launched = true
	go func() {
		defer func() { <-g.jobs.slots }()
		ctx, cancel := context.WithDeadline(context.WithValue(g.jobs.life, cloudJobKey{}, true), expires)
		defer cancel()
		status, out, h := g.executeQueued(ctx, k.id, path, headers, body)
		var data any
		if json.Valid(out) {
			data = json.RawMessage(out)
		} else if strings.HasPrefix(h.Get("Content-Type"), "text/") && utf8.Valid(out) {
			data = string(out)
		} else {
			data = map[string]any{"content_type": h.Get("Content-Type"), "content_base64": out}
		}
		result, err := json.Marshal(map[string]any{"data": data, "status_code": status})
		if err == nil {
			finish, done := context.WithTimeout(context.Background(), 10*time.Second)
			defer done()
			_, err = g.db.ExecContext(finish, `UPDATE jobs SET status='success',result_payload=$2::jsonb,updated_at=now() WHERE id=$1 AND status='running'`, id, string(result))
		}
		if err != nil {
			log.Printf("persist job %d: %T", id, err)
		}
	}()
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	location := (&url.URL{Scheme: scheme, Host: r.Host, Path: "/jobs/" + strconv.Itoa(id)}).String()
	w.Header().Set("Location", location)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(202)
	return json.NewEncoder(w).Encode(map[string]any{"job_id": id, "team_id": k.team, "status_url": location})
}

// Retain file metadata in the job history while transmitting the original bytes
// only in the live request.
func jobSnapshot(media string, body []byte, fields object) (any, error) {
	if !strings.HasPrefix(strings.ToLower(media), "multipart/") {
		return fields, nil
	}
	_, p, err := mime.ParseMediaType(media)
	if err != nil {
		return nil, err
	}
	rd := multipart.NewReader(bytes.NewReader(body), p["boundary"])
	files := []map[string]any{}
	snapshot := map[string]any{}
	for {
		part, err := rd.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if part.FileName() == "" {
			b, err := io.ReadAll(part)
			if err != nil {
				return nil, err
			}
			snapshot[part.FormName()] = string(b)
			continue
		}
		size, err := io.Copy(io.Discard, part)
		if err != nil {
			return nil, err
		}
		files = append(files, map[string]any{"field_name": part.FormName(), "filename": part.FileName(), "size": size, "content_type": part.Header.Get("Content-Type")})
	}
	snapshot["files"] = files
	return snapshot, nil
}

func (g *Gateway) jobStatus(w http.ResponseWriter, r *http.Request, k gatewayKey, id int) {
	var owner, team sql.NullInt64
	var status string
	var result []byte
	var failure sql.NullString
	var created, updated time.Time
	err := g.db.QueryRowContext(r.Context(), `SELECT api_key_id,team_id,status,result_payload,error_message,created_at,updated_at FROM jobs WHERE id=$1`, id).Scan(&owner, &team, &status, &result, &failure, &created, &updated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		reject(w, "Job not found", 404)
		return
	case err != nil:
		reject(w, "Gateway database unavailable", 503)
		return
	case !owner.Valid || owner.Int64 != int64(k.id) || team.Int64 != int64(k.team):
		reject(w, "Not authorized to access this job", 403)
		return
	}
	payload := map[string]any{"job_id": id, "team_id": nil, "status": status, "created_at": created, "updated_at": updated, "result": nil, "error": nil}
	if team.Valid {
		payload["team_id"] = team.Int64
	}
	code := 200
	if status == "success" && len(result) > 0 {
		payload["result"] = json.RawMessage(result)
		var value struct {
			Status int             `json:"status_code"`
			Data   json.RawMessage `json:"data"`
		}
		if json.Unmarshal(result, &value) == nil && value.Status >= 400 && value.Status <= 599 {
			code = value.Status
			payload["result"] = nil
			payload["error"] = jobError(value.Data, http.StatusText(code))
		}
	} else if status == "failed" {
		code = 500
		payload["error"] = jobError(nil, failure.String)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

func jobError(body []byte, fallback string) any {
	fields := parseObject(body)
	if nested := parseObject(fields["error"]); nested != nil {
		return map[string]any{"error": nested}
	}
	for _, s := range []string{"detail", "message", "error"} {
		if text := batchText(fields[s]); text != "" {
			fallback = text
			break
		}
	}
	return map[string]any{"error": map[string]any{"message": fallback, "type": "upstream_error", "code": nil, "param": nil}}
}
