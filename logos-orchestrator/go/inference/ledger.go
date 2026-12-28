// Package inference handles inference requests routed through a GPU worker.
package inference

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

const beginSQL = `INSERT INTO log_entry(timestamp_request,api_key_id,team_id,user_id,environment,privacy_level,client_ip,input_payload,headers,request_id,timeout_s,benchmark_job_id,orchestrator_owner,model_id,initial_priority,queue_depth_at_enqueue,provider_id)
 VALUES($1,$2,$3,$4,nullif($5,''),$6::logging_enum,$7,CASE WHEN pg_input_is_valid($8::text,'jsonb') THEN $8::jsonb END,$9::jsonb,gen_random_uuid()::text,$10::double precision,$11,nullif($12::bigint,0),nullif($13::bigint,0),nullif($14,''),CASE WHEN $13<>0 THEN $15::int END,nullif($16::bigint,0))
 RETURNING id,request_id`

const routeSQL = `UPDATE log_entry SET model_id=$2,provider_id=$3,timestamp_forwarding=$9::timestamptz,timestamp_provider_call=CASE WHEN $4 THEN $9::timestamptz END,
 queue_wait_ms=greatest(0,extract(epoch from ($9::timestamptz-timestamp_request))*1000),was_cold_start=$5,rate_limit_admitted=$4,requested_model=nullif($6,''),
 priority_when_scheduled=initial_priority,queue_depth_at_schedule=$7,queue_depth_at_arrival=$7,
 classification_statistics=CASE WHEN jsonb_typeof($8::jsonb)='array'
 THEN coalesce(classification_statistics,'{}'::jsonb) || jsonb_build_object('routing_decision',jsonb_build_object('candidates',$8::jsonb))
 ELSE classification_statistics END WHERE id=$1 AND result_status IS NULL`

// LedgerQueries holds the two statements that must complete before dispatch.
// Both writes stay synchronous so a failed log cannot start provider work.
type LedgerQueries struct {
	insert, route *sql.Stmt
}

func PrepareLedger(ctx context.Context, db *sql.DB) (LedgerQueries, error) {
	insert, err := db.PrepareContext(ctx, beginSQL)
	if err != nil {
		return LedgerQueries{}, fmt.Errorf("insert request: %w", err)
	}
	route, err := db.PrepareContext(ctx, routeSQL)
	if err != nil {
		insert.Close()
		return LedgerQueries{}, fmt.Errorf("record dispatch: %w", err)
	}
	return LedgerQueries{insert: insert, route: route}, nil
}

func (q LedgerQueries) Close() {
	if q.insert != nil {
		q.insert.Close()
		q.route.Close()
	}
}

type ledger struct {
	queries LedgerQueries
	db      *sql.DB
	owner   int64
	route   routingObservation
}
type requestRecord struct {
	requested, effort string
	id                int64
	request           string
	level             string
	start             time.Time
}

func requestedAlias(ctx context.Context, requested, resolved string) string {
	if name := protocols.JobRequestedModel(ctx); name != "" {
		requested = name
	}
	if requested == resolved {
		return ""
	}
	return requested
}

func logLevel(h http.Header, fallback string) string {
	value := strings.TrimSpace(h.Get("Logos-Logging"))
	if value == "" {
		value = strings.TrimSpace(h.Get("Logos_Logging"))
	}
	switch strings.ToUpper(value) {
	case "":
		return fallback
	case "YES", "FULL":
		return "FULL"
	default:
		return "BILLING"
	}
}

// PostgreSQL JSONB rejects NUL and unpaired UTF-16 surrogates. Normalize
// escaped strings before logging while preserving numeric precision, object
// order and literal backslashes in otherwise valid request/response JSON.
func auditJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	if !bytes.Contains(raw, []byte(`\u`)) {
		return string(raw)
	}
	var out bytes.Buffer
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			out.WriteByte(raw[i])
			i++
			continue
		}
		start := i
		i++
		for i < len(raw) && raw[i] != '"' {
			if raw[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(raw) {
			return nil
		}
		i++
		token := raw[start:i]
		if !bytes.Contains(token, []byte(`\u`)) {
			out.Write(token)
			continue
		}
		var value string
		if json.Unmarshal(token, &value) != nil {
			return nil
		}
		encoded, _ := json.Marshal(strings.ReplaceAll(value, "\x00", ""))
		out.Write(encoded)
	}
	return out.String()
}

func (l ledger) begin(ctx context.Context, key identity.Caller, r *http.Request, payload json.RawMessage, ip string, at time.Time, clientTimeout time.Duration) (requestRecord, error) {
	return beginRecord(ctx, l.db, l.queries.insert, l.owner, l.route, key, r, payload, ip, at, clientTimeout)
}

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func beginRecord(ctx context.Context, db rowReader, insert *sql.Stmt, owner int64, route routingObservation, key identity.Caller, r *http.Request, payload json.RawMessage, ip string, at time.Time, clientTimeout time.Duration) (requestRecord, error) {
	rec := requestRecord{level: logLevel(r.Header, key.LogLevel), start: at}
	var apiKey, benchmarkID any = key.ID, nil
	if t, ok := ctx.Value(benchmarkKey{}).(BenchmarkTarget); ok {
		apiKey = nil
		benchmarkID = t.Job
		rec.level = "FULL"
	}
	var input, headers, addr any
	if rec.level == "FULL" {
		input = auditJSON(payload)
		addr = ip
		redacted := make(map[string]string, len(r.Header))
		for name, values := range r.Header {
			name = strings.ToLower(name)
			value := strings.Join(values, ", ")
			for _, marker := range []string{"authorization", "cookie", "key", "secret", "token"} {
				if strings.Contains(name, marker) {
					value = "[REDACTED]"
					break
				}
			}
			redacted[name] = value
		}
		encoded, err := json.Marshal(redacted)
		if err != nil {
			return rec, err
		}
		headers = auditJSON(encoded)
	}
	var timeoutSeconds any
	if clientTimeout > 0 && clientTimeout.Seconds() <= 2147483647 {
		timeoutSeconds = clientTimeout.Seconds()
	}
	args := []any{at, apiKey, key.Team, key.User, key.Environment, rec.level, addr, input, headers, timeoutSeconds, benchmarkID, owner, route.model, route.priority, route.enqueued, route.provider}
	var row *sql.Row
	if insert != nil {
		row = insert.QueryRowContext(ctx, args...)
	} else {
		row = db.QueryRowContext(ctx, beginSQL, args...)
	}
	err := row.Scan(&rec.id, &rec.request)
	return rec, err
}

func (l ledger) routed(ctx context.Context, rec requestRecord, model, provider int64, admitted bool, cold bool) error {
	// Use the process clock throughout. The PostgreSQL host can have a
	// different clock offset. The initial dispatch marker is visible while
	// in flight and is refined with the RPC boundaries on settlement.
	candidates, err := json.Marshal(l.route.candidates)
	if err != nil {
		return err
	}
	args := []any{rec.id, model, provider, admitted, cold, strings.ReplaceAll(rec.requested, "\x00", ""), l.route.scheduled, string(candidates), time.Now()}
	if l.queries.route != nil {
		_, err = l.queries.route.ExecContext(ctx, args...)
	} else {
		_, err = l.db.ExecContext(ctx, routeSQL, args...)
	}
	return err
}

type observation struct {
	interruptedBeforeDispatch bool
	availableVRAMMB           *int32
	utilizationAtArrival      *float64
	called, returned          *time.Time
	counts                    billingcounts.Counts
	firstToken                *time.Time
	tier                      string
	response                  json.RawMessage
}

func (l ledger) settle(ctx context.Context, rec requestRecord, out observation, status, message string) error {
	if out.interruptedBeforeDispatch {
		// Routing marks the proposed provider call before the command waits
		// for its socket writer. No provider work took place in this case.
		_, err := l.db.ExecContext(ctx, `UPDATE log_entry SET result_status='error',timestamp_response=$2,
 timestamp_provider_call=NULL,error_message=coalesce(error_message,'Request interrupted before it was forwarded.')
 WHERE id=$1 AND result_status IS NULL AND timestamp_response IS NULL AND timestamp_provider_response IS NULL
 AND (timestamp_provider_call IS NULL OR timestamp_provider_call=timestamp_forwarding)`, rec.id, time.Now())
		return err
	}
	// Commit delivery and usage before pricing. A failed snapshot can be
	// retried from the persisted quantities without replaying the response.
	if err := l.recordOutcome(ctx, rec, out, status, message); err != nil {
		return err
	}
	_, err := l.db.ExecContext(ctx, `UPDATE log_entry l SET cost_finalized=true,(settled_cost_micro_cents,classification_statistics)=(
  WITH priced AS MATERIALIZED(SELECT logos_price_recorded_usage(l.id,l.model_id,l.provider_id,coalesce(l.timestamp_response,l.timestamp_request),l.service_tier,l.result_status::text) as amount)
  SELECT amount, logos_merge_billing_metadata(l.classification_statistics,jsonb_build_object('issue',CASE WHEN amount IS NULL AND l.result_status='success'
  AND EXISTS(SELECT FROM providers WHERE id=l.provider_id AND provider_type='cloud') THEN 'unknown_price' END)) FROM priced)
  WHERE id=$1 AND result_status=$2::result_status_enum AND cache_hit IS NOT TRUE`, rec.id, status)
	if err != nil {
		return fmt.Errorf("snapshot settled cost: %w", err)
	}
	return nil
}

func (l ledger) recordOutcome(ctx context.Context, rec requestRecord, out observation, status, message string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var response any
	if rec.level == "FULL" && len(out.response) > 0 {
		response = auditJSON(out.response)
	}
	if len([]rune(message)) > 500 {
		message = string([]rune(message)[:500])
	}
	result, err := tx.ExecContext(ctx, `UPDATE log_entry SET result_status=$2::result_status_enum,timestamp_response=$10,
 timestamp_provider_call=$8,timestamp_provider_response=$9,time_at_first_token=$3,service_tier=nullif($4,''),
 available_vram_mb=$11,utilization_at_arrival=$12,
 reasoning_effort=nullif($7,''),error_message=nullif($5,''),response_payload=CASE WHEN pg_input_is_valid($6::text,'jsonb') THEN $6::jsonb END
 WHERE id=$1 AND result_status IS NULL`, rec.id, status, out.firstToken, out.tier, strings.ReplaceAll(message, "\x00", ""), response,
		strings.ReplaceAll(rec.effort, "\x00", ""), out.called, out.returned, time.Now(), out.availableVRAMMB, out.utilizationAtArrival)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if len(out.counts) > 0 {
		raw, err := json.Marshal(out.counts)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO token_types(name,description) SELECT key,'' FROM jsonb_each_text($1::jsonb)
   WHERE value::bigint BETWEEN 0 AND 2147483647 ORDER BY key ON CONFLICT(name) DO NOTHING`, string(raw))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO usage_tokens(log_entry_id,type_id,token_count)
   SELECT $1,t.id,j.value::int FROM jsonb_each_text($2::jsonb) j JOIN token_types t ON t.name=j.key WHERE j.value::bigint BETWEEN 0 AND 2147483647
   ON CONFLICT(log_entry_id,type_id) DO UPDATE SET token_count=excluded.token_count`, rec.id, string(raw))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
