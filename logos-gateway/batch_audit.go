package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

// File bytes stay in the Files API. A FULL control entry contains only the
// upload summary or the creation body; per-line charges have separate entries.
type batchAudit struct {
	http.ResponseWriter
	status, provider int
	ready            bool
	summary          []byte
	requests         int
	directModels     map[string]bool
}

func (w *batchAudit) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		w.ResponseWriter.WriteHeader(status)
	}
}
func (w *batchAudit) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// Count requests during validation. Tool models are part of the permitted
// model list but do not represent additional request lines.
func (w *batchAudit) inspectUpload(content []byte, level string) ([]string, error) {
	if level != "FULL" {
		return inspectBatchLines(content, nil)
	}
	w.directModels = map[string]bool{}
	return inspectBatchLines(content, func(_, _ object, name, _ string) error {
		w.requests++
		w.directModels[strings.ToLower(name)] = true
		return nil
	})
}

func (w *batchAudit) upload(u *batchUpload, provider int, catalog map[string]batchModel) {
	w.provider = provider
	w.ready = true
	if w.directModels == nil {
		return
	}
	execution := "logos"
	if provider != 0 {
		execution = "provider"
	}
	ids := make([]int, 0, len(w.directModels))
	names := make([]string, 0, len(u.models))
	for _, name := range u.models {
		model := catalog[name]
		names = append(names, model.name)
		if w.directModels[name] {
			ids = append(ids, model.id)
		}
	}
	sort.Ints(ids)
	sort.Strings(names)
	w.summary, _ = json.Marshal(map[string]any{
		"purpose": "batch", "filename": u.filename, "size": len(u.content),
		"requests": w.requests, "model_ids": ids, "models": names, "execution": execution,
	})
}

func (g *Gateway) recordBatchControl(w *batchAudit, k gatewayKey, start time.Time, err error) {
	if !w.ready {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status := "success"
	failure := ""
	if w.status >= 400 {
		status = "error"
		failure = http.StatusText(w.status)
		if err != nil {
			if e, ok := err.(*batchError); ok {
				failure = e.message
			}
		}
	}
	var input any
	if k.level == "FULL" {
		input = payloadValue(w.summary)
	}
	_, e := g.db.ExecContext(ctx, `INSERT INTO log_entry(timestamp_request,timestamp_forwarding,timestamp_response,request_id,api_key_id,team_id,user_id,environment,
 provider_id,privacy_level,input_payload,result_status,error_message,cost_finalized,settled_cost_micro_cents)
 VALUES($1,now(),now(),'batch-api-'||gen_random_uuid(),$2,nullif($3,0),nullif($4,0),$5,nullif($6,0),$7::logging_enum,
 CASE WHEN pg_input_is_valid($8::text,'jsonb') THEN $8::jsonb END,$9::result_status_enum,nullif($10,''),true,0)`,
		optionalTime(start), k.id, k.team, k.user, k.environment, w.provider, k.level, input, status, truncateError(failure))
	if e != nil {
		log.Printf("batch control log unavailable: %T", e)
	}
}
