package nightly

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lib/pq"
	"logos.local/orchestrator/internal/pythonjson"
)

const maxSnapshot = 5_000_000

type data = map[string]any
type target struct {
	Pair, Model, Provider int64
	Name, Kind            string
}

func (a *API) target(ctx context.Context, id int64) (t target, err error) {
	err = a.DB.QueryRowContext(ctx, `SELECT mp.id,m.id,m.name,p.id,p.provider_type FROM model_provider mp JOIN models m ON m.id=mp.model_id JOIN providers p ON p.id=mp.provider_id WHERE mp.id=$1`, id).Scan(&t.Pair, &t.Model, &t.Name, &t.Provider, &t.Kind)
	return
}

var openAIFields = strings.Fields("messages tools tool_choice parallel_tool_calls response_format temperature top_p top_k min_p seed stop ignore_eos max_tokens max_completion_tokens frequency_penalty presence_penalty repetition_penalty logit_bias reasoning_effort chat_template_kwargs")
var messagesFields = strings.Fields("messages system thinking max_tokens temperature top_p top_k stop_sequences tools tool_choice output_config context_management")
var ignoredFields = strings.Fields("model stream stream_options user metadata headers api_key authorization")

func validateText(v any, native bool) bool {
	switch value := v.(type) {
	case nil, string:
		return true
	case []any:
		for _, entry := range value {
			block, ok := entry.(map[string]any)
			if !ok {
				return false
			}
			switch block["type"] {
			case "text":
			case "tool_use", "thinking", "redacted_thinking":
				if !native {
					return false
				}
			case "tool_result":
				if !native || !validateText(block["content"], true) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	return false
}
func nativeMessages(p data, messages, tools []any) bool {
	for _, k := range []string{"system", "thinking", "stop_sequences", "output_config"} {
		if _, ok := p[k]; ok {
			return true
		}
	}
	for _, raw := range tools {
		t, _ := raw.(map[string]any)
		if _, ok := t["input_schema"]; ok {
			return true
		}
	}
	for _, raw := range messages {
		m, _ := raw.(map[string]any)
		blocks, _ := m["content"].([]any)
		for _, v := range blocks {
			b, _ := v.(map[string]any)
			if typ, _ := b["type"].(string); slices.Contains([]string{"tool_use", "tool_result", "thinking", "redacted_thinking"}, typ) {
				return true
			}
		}
	}
	return false
}
func input(raw []byte, recent bool) (data, string, error) {
	var p data
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&p) != nil || p == nil {
		return nil, "", errors.New("Every source request must contain a JSON object")
	}
	messages, ok := p["messages"].([]any)
	if !ok || len(messages) == 0 {
		return nil, "", errors.New("Every source request must contain messages")
	}
	tools, tOK := p["tools"].([]any)
	if recent && p["tools"] != nil && !tOK {
		return nil, "", errors.New("Source messages and tools must be arrays")
	}
	native := recent && nativeMessages(p, messages, tools)
	allowed := openAIFields
	op := "chat/completions"
	if native {
		allowed = messagesFields
		op = "messages"
	}
	out := data{}
	for k, v := range p {
		if slices.Contains(allowed, k) {
			out[k] = v
		} else if !slices.Contains(ignoredFields, k) {
			return nil, "", errors.New("A source request has unsupported inference controls")
		}
	}
	for _, item := range messages {
		m, _ := item.(map[string]any)
		role, _ := m["role"].(string)
		if native && role != "user" && role != "assistant" || !native && !slices.Contains([]string{"system", "developer", "user", "assistant", "tool"}, role) {
			return nil, "", errors.New("Unsupported message role")
		}
		if !validateText(m["content"], native) {
			return nil, "", errors.New("Request snapshots currently support text and client-side tool content only")
		}
	}
	if native && !validateText(p["system"], true) {
		return nil, "", errors.New("Unsupported Messages content")
	}
	if recent {
		for _, item := range tools {
			t, _ := item.(map[string]any)
			_, schema := t["input_schema"].(map[string]any)
			_, kind := t["type"]
			if native && (!schema || kind && t["type"] != "custom") || !native && t["type"] != "function" {
				return nil, "", errors.New("Server-side tools cannot enter a request replay")
			}
		}
	}
	return out, op, nil
}

type snapshot struct {
	coding     data
	ID         string `json:"id"`
	Name       string `json:"name"`
	Model      int64  `json:"model_id"`
	ModelName  string `json:"model_name"`
	Provenance string `json:"provenance"`
	Count      int    `json:"request_count"`
	Created    string `json:"created_at,omitempty"`
}

func content(model int64, provenance string, requests []data) (string, string, error) {
	b, e := json.Marshal(data{"model_id": model, "provenance": provenance, "requests": requests})
	if e != nil {
		return "", "", e
	}
	s, e := pythonjson.Format(b, true)
	if e != nil {
		return "", "", e
	}
	if len(s) > maxSnapshot {
		return "", "", bad("The snapshot exceeds 5 MB")
	}
	hash := sha256.Sum256([]byte(s))
	return hex.EncodeToString(hash[:]), s, nil
}
func (a *API) save(ctx context.Context, meta snapshot, requests []data) (snapshot, error) {
	id, _, e := content(meta.Model, meta.Provenance, requests)
	if e != nil {
		return meta, e
	}
	raw, e := json.Marshal(requests)
	if e != nil {
		return meta, e
	}
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return meta, e
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(ctx, `INSERT INTO benchmark_workloads(id,name,model_id,model_name,provenance,requests,request_count)
 VALUES($1,$2,$3,$4,$5,$6::jsonb,$7) ON CONFLICT(id) DO NOTHING`, id, meta.Name, meta.Model, meta.ModelName, meta.Provenance, string(raw), len(requests))
	if e != nil {
		return meta, e
	}
	e = tx.QueryRowContext(ctx, `SELECT id,name,model_id,model_name,provenance,request_count,to_char(created_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US')||'+00:00' FROM benchmark_workloads WHERE id=$1`, id).Scan(&meta.ID, &meta.Name, &meta.Model, &meta.ModelName, &meta.Provenance, &meta.Count, &meta.Created)
	if e != nil {
		return meta, e
	}
	return meta, tx.Commit()
}

type selection struct {
	IDs        []int64 `json:"log_ids"`
	Name       string  `json:"name"`
	Provenance string  `json:"provenance"`
	Pair       int64   `json:"model_provider_id"`
	Days       *int    `json:"lookback_days"`
}
type invalidInput struct{ string }

func (e invalidInput) Error() string { return e.string }
func bad(msg string) error           { return invalidInput{msg} }
func (a *API) explicit(ctx context.Context, p selection) (snapshot, []data, error) {
	var meta snapshot
	if p.Name == "" || strings.TrimSpace(p.Name) == "" || utf8.RuneCountInString(p.Name) > 128 || p.Provenance != "production" && p.Provenance != "synthetic" {
		return meta, nil, bad("A workload name and provenance are required")
	}
	seen := map[int64]bool{}
	if len(p.IDs) < 1 || len(p.IDs) > 100 {
		return meta, nil, bad("Select 1 to 100 distinct request IDs")
	}
	for _, id := range p.IDs {
		if id <= 0 || seen[id] {
			return meta, nil, bad("Select 1 to 100 distinct request IDs")
		}
		seen[id] = true
	}
	rows, e := a.DB.QueryContext(ctx, `SELECT l.id,l.model_id,m.name,l.privacy_level::text,l.result_status::text,
 coalesce(l.environment,''),l.input_payload FROM log_entry l LEFT JOIN models m ON m.id=l.model_id WHERE l.id=ANY($1::int[]) ORDER BY array_position($1::int[],l.id)`, pq.Array(p.IDs))
	if e != nil {
		return meta, nil, e
	}
	defer rows.Close()
	var out []data
	meta.Name = strings.TrimSpace(p.Name)
	meta.Provenance = p.Provenance
	for rows.Next() {
		var id int64
		var model sql.NullInt64
		var name, privacy, status sql.NullString
		var env string
		var raw []byte
		if e = rows.Scan(&id, &model, &name, &privacy, &status, &env, &raw); e != nil {
			return meta, nil, e
		}
		if !model.Valid || len(out) > 0 && meta.Model != model.Int64 {
			return meta, nil, bad("Source requests must resolve to one model")
		}
		if privacy.String != "FULL" || status.String != "success" {
			return meta, nil, bad("Only successful FULL requests can enter a snapshot")
		}
		if env == "model-provider-benchmark" {
			return meta, nil, bad("Benchmark replays cannot become source requests")
		}
		body, _, e := input(raw, false)
		if e != nil {
			return meta, nil, bad(e.Error())
		}
		meta.Model = model.Int64
		meta.ModelName = name.String
		out = append(out, data{"source_log_id": id, "body": body})
	}
	if e := rows.Err(); e != nil {
		return meta, nil, e
	}
	if len(out) != len(p.IDs) {
		return meta, nil, bad("A selected source request no longer exists")
	}
	return meta, out, nil
}
func (a *API) recent(ctx context.Context, p selection) (snapshot, []data, error) {
	var meta snapshot
	if p.Pair < 1 || p.Days != nil && !slices.Contains([]int{1, 3, 7}, *p.Days) {
		return meta, nil, bad("Choose a window of 1, 3 or 7 days")
	}
	t, e := a.target(ctx, p.Pair)
	if errors.Is(e, sql.ErrNoRows) || e == nil && t.Kind != "logosnode" {
		return meta, nil, bad("Nightly benchmarks require a Logos worker")
	}
	if e != nil {
		return meta, nil, e
	}
	limit := 100
	meta = snapshot{Name: "Latest 100 FULL requests", Model: t.Model, ModelName: t.Name, Provenance: "production"}
	if p.Days != nil {
		limit = 500
		suffix := "days"
		if *p.Days == 1 {
			suffix = "day"
		}
		meta.Name = fmt.Sprintf("FULL requests · last %d %s", *p.Days, suffix)
	}
	tx, e := a.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if e != nil {
		return meta, nil, e
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(ctx, `DECLARE workload_rows NO SCROLL CURSOR FOR SELECT id,input_payload FROM log_entry WHERE model_id=$1 AND privacy_level='FULL' AND result_status='success'
 AND environment IS DISTINCT FROM 'model-provider-benchmark' AND timestamp_request BETWEEN coalesce(now()-$2::integer*interval '24 hours','-infinity'::timestamptz) AND now()
 AND timestamp_response<=now() AND input_payload IS NOT NULL AND octet_length(input_payload::text)<=$3 ORDER BY timestamp_request DESC,id DESC`, t.Model, p.Days, maxSnapshot)
	if e != nil {
		return meta, nil, e
	}
	requests := []data{}
	_, s, e := content(t.Model, "production", requests)
	if e != nil {
		return meta, nil, e
	}
	size := len(s)
	done := false
	for !done {
		rows, e := tx.QueryContext(ctx, "FETCH FORWARD 10 FROM workload_rows")
		if e != nil {
			return meta, nil, e
		}
		count := 0
		for rows.Next() {
			count++
			var id int64
			var raw []byte
			if e := rows.Scan(&id, &raw); e != nil {
				return meta, nil, e
			}
			body, op, e := input(raw, true)
			if e != nil {
				continue
			}
			entry := data{"source_log_id": id, "body": body, "operation": op}
			b, e := json.Marshal(entry)
			if e != nil {
				continue
			}
			encoded, e := pythonjson.Format(b, true)
			if e != nil {
				continue
			}
			extra := len(encoded)
			if len(requests) > 0 {
				extra++
			}
			if size+extra > maxSnapshot {
				if len(requests) > 0 {
					done = true
					break
				}
				continue
			}
			requests = append(requests, entry)
			size += extra
			if len(requests) == limit {
				done = true
				break
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return meta, nil, e
		}
		if count < 10 {
			break
		}
	}
	if len(requests) == 0 {
		return meta, nil, bad("No replayable successful FULL requests for this model.")
	}
	return meta, requests, nil
}
func (a *API) workloads(w http.ResponseWriter, r *http.Request) {
	var p selection
	if !receive(w, r, &p) {
		return
	}
	var meta snapshot
	var rows []data
	var e error
	if p.Pair != 0 {
		if p.IDs != nil || p.Name != "" || p.Provenance != "" {
			fail(w, 422, "Invalid request body")
			return
		}
		meta, rows, e = a.recent(r.Context(), p)
	} else {
		if p.Days != nil {
			fail(w, 422, "Invalid request body")
			return
		}
		meta, rows, e = a.explicit(r.Context(), p)
	}
	if e == nil {
		meta, e = a.save(r.Context(), meta, rows)
	}
	if e != nil {
		var f invalidInput
		if errors.As(e, &f) {
			fail(w, 400, e.Error())
		} else {
			fail(w, 503, "Benchmark storage unavailable")
		}
		return
	}
	reply(w, 200, meta)
}
