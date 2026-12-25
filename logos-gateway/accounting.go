package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

type timing struct{ call, first, end time.Time }

func optionalTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Truncate(time.Microsecond)
}

func payloadValue(body []byte) any {
	// PostgreSQL text cannot carry literal NULs. pg_input_is_valid below also
	// handles otherwise valid JSON with an escaped NUL or invalid Unicode pair.
	if len(body) == 0 || bytes.IndexByte(body, 0) >= 0 || !utf8.Valid(body) {
		return nil
	}
	return string(body)
}

func truncateError(s string) string {
	r := []rune(strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "�"))
	if len(r) > 500 {
		r = r[:500]
	}
	return string(r)
}

func (g *Gateway) reserve(ctx context.Context, k gatewayKey, d deployment, start time.Time) (int, error) {
	cost := g.admission.config.reservation
	prefix := "gw-"
	if ctx.Value(batchPriorityKey{}) != nil {
		// The row still participates in gateway crash recovery; a managed batch line has no flat hold.
		prefix = "gw-batch-"
		cost = 0
	}
	admitted := time.Now()
	if start.IsZero() || start.After(admitted) {
		start = admitted
	}
	var input any
	if k.level == "FULL" {
		input = payloadValue(k.input)
	}
	var id int
	err := g.db.QueryRowContext(ctx, `INSERT INTO log_entry
 (timestamp_request,timestamp_forwarding,api_key_id,team_id,user_id,environment,model_id,provider_id,request_id,cost_finalized,settled_cost_micro_cents,privacy_level,input_payload,reasoning_effort,requested_model)
 VALUES($1,$2,$3,nullif($4,0),nullif($5,0),$6,$7,$8,$13::text||gen_random_uuid(),true,nullif($9::bigint,0),$10::logging_enum,
 CASE WHEN pg_input_is_valid($11::text,'jsonb') THEN $11::jsonb END,nullif($12,''),$14::text) RETURNING id`,
		optionalTime(start), optionalTime(admitted), k.id, k.team, k.user, k.environment, d.model, d.provider, cost, k.level, input, k.reasoningEffort, prefix, d.requestedModel()).Scan(&id)
	if err == nil && cost > 0 {
		k.budget.note(&g.admission.snapshots, cost)
	}
	return id, err
}

// With known token types this is a single autocommit statement. The ledger
// update claims an in-flight row; the usage insert depends on its RETURNING
// clause, so a retry or stale sweep cannot append usage to an already settled row.
const settleSQL = `WITH quantities AS MATERIALIZED (
 SELECT key AS name,value::integer AS amount FROM jsonb_each_text($9::jsonb)
 WHERE value::bigint <= 2147483647
), types AS MATERIALIZED (
 SELECT t.id,q.amount FROM quantities q JOIN token_types t USING(name)
), complete AS (
 SELECT (SELECT count(*) FROM types)=(SELECT count(*) FROM quantities) AS known
), claimed AS (
 UPDATE log_entry SET timestamp_response=$2, timestamp_provider_call=coalesce($3::timestamptz,timestamp_provider_call),
 time_at_first_token=coalesce($4::timestamptz,time_at_first_token),timestamp_provider_response=coalesce($5::timestamptz,timestamp_provider_response),
 reasoning_effort=coalesce(nullif($16::text,''),reasoning_effort),
 result_status=$6::result_status_enum,service_tier=nullif($7,''),error_message=nullif($8,''),
 response_payload=CASE WHEN privacy_level='FULL' AND pg_input_is_valid($11::text,'jsonb') THEN $11::jsonb ELSE response_payload END,
 cost_finalized=true,(settled_cost_micro_cents,classification_statistics)=(WITH priced AS MATERIALIZED (
 SELECT coalesce(CASE WHEN $15::boolean THEN 0
             WHEN $12::boolean THEN logos_price_image_request(model_id,provider_id,$2::timestamptz,nullif($7,''),$9::jsonb,nullif($13::int,0),$14::jsonb)
             WHEN $9::jsonb <> '{}'::jsonb THEN logos_price_usage(model_id,provider_id,$2::timestamptz,nullif($7,''),$9::jsonb)
        END, CASE WHEN $9::jsonb->'total_tokens'='0'::jsonb THEN 0 END) AS amount)
 SELECT CASE WHEN amount IS NOT NULL THEN amount
             WHEN $6::result_status_enum='success' AND request_id LIKE 'gw-batch-%' THEN NULL
             WHEN $6::result_status_enum='success' OR $17::boolean THEN
                 CASE WHEN settled_cost_micro_cents>0 THEN settled_cost_micro_cents ELSE $10::bigint END
             WHEN NOT $12 THEN 0 END,
        logos_merge_billing_metadata(classification_statistics,jsonb_build_object(
          'image_tool',CASE WHEN $14::jsonb IS NOT NULL THEN jsonb_build_object('model_id',nullif($13::int,0),'quantities',$14::jsonb) END,
          'issue',CASE WHEN ($6::result_status_enum='success' OR $17::boolean) AND NOT $15 THEN
                     CASE WHEN request_id LIKE 'gw-batch-%' THEN CASE WHEN amount IS NULL THEN 'unknown_price' END
                          WHEN NOT $12 AND $9::jsonb ? 'usage_estimated' THEN 'fallback_missing_usage'
                          WHEN amount IS NULL THEN
                             CASE WHEN (coalesce($14::jsonb,$9::jsonb) - 'image_generation_request')='{}'::jsonb
                                  THEN 'fallback_missing_usage' ELSE 'fallback_missing_price' END END END))
 FROM priced)
 WHERE id=$1 AND result_status IS NULL AND (SELECT known FROM complete) RETURNING id
), recorded AS (
 INSERT INTO usage_tokens(log_entry_id,type_id,token_count)
 SELECT claimed.id,types.id,types.amount FROM claimed CROSS JOIN types
 ON CONFLICT (log_entry_id,type_id) DO UPDATE SET token_count=excluded.token_count
)
SELECT known FROM complete`

func ledgerCounts(c capture) usage {
	result := usage{}
	if c.nothing {
		return result
	}
	for name, n := range c.counts {
		if strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0) || n < 0 {
			continue
		}
		// Images use zero modality counts and can report more pixels than an int32 usage row holds.
		// Price that measurement in full; the ledger insert bounds the stored counter separately.
		if c.image != nil || n > 0 && n <= math.MaxInt32 {
			result[name] = n
		}
	}
	return result
}

func (g *Gateway) settle(id int, t timing, c capture, failure string) error {
	if id == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	status := "success"
	if failure != "" {
		status = "error"
	}
	billable := ledgerCounts(c)
	if c.meteredZero && c.onlyTextUnits() && failure == "" {
		// Preserve a zero measured total so recovery can distinguish it from missing usage.
		billable["total_tokens"] = 0
	}
	if failure == "" && !c.nothing {
		c.meter.addTo(billable)
	}
	if failure != "" && c.image == nil {
		// Keep estimates for agent requests that may have reached the provider.
		if billable["usage_estimated"] > 0 && !c.chargeUnknown {
			clear(billable)
		}
		delete(billable, "billed_requests")
		delete(billable, "billed_input_characters")
		delete(billable, "billed_output_images")
		delete(billable, "billed_output_pixels")
	}
	counts, err := json.Marshal(billable)
	if err != nil {
		return err
	}
	at := optionalTime(time.Now())
	args := []any{id, at, optionalTime(t.call), optionalTime(t.first), optionalTime(t.end), status, c.tier, truncateError(failure), string(counts), g.admission.config.estimate(), payloadValue(c.responseBody)}
	imageModel := 0
	if c.image != nil {
		imageModel = c.image.model
	}
	args = append(args, c.image != nil, imageModel, c.image.toolJSON(), c.nothing, c.resentEffort, c.chargeUnknown)
	var known bool
	if err = g.db.QueryRowContext(ctx, settleSQL, args...).Scan(&known); err != nil || known {
		return err
	}
	// Type registration is off the common path and committed before reacquiring
	// a statement snapshot. ON CONFLICT may wait for another registrar whose ID
	// would be invisible inside our original statement.
	_, err = g.db.ExecContext(ctx, `INSERT INTO token_types(name,description)
 SELECT key,'' FROM jsonb_each_text($2::jsonb) WHERE value::bigint <= 2147483647 AND EXISTS
 (SELECT 1 FROM log_entry WHERE id=$1 AND result_status IS NULL)
 ORDER BY key ON CONFLICT(name) DO NOTHING`, id, string(counts))
	if err != nil {
		return err
	}
	return g.db.QueryRowContext(ctx, settleSQL, args...).Scan(&known)
}
