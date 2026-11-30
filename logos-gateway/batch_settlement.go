package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func (g *Gateway) startBatches(ctx context.Context) {
	interval := time.Duration(batchSetting("LOGOS_BATCH_RECONCILE_INTERVAL_S", 300)) * time.Second
	go scheduled(ctx, "provider batch reconciliation", interval, g.reconcileBatches)
}
func (g *Gateway) reconcileBatches(ctx context.Context) error {
	rows, err := g.db.QueryContext(ctx, batchObjectsSQL+" WHERE b.kind='batch' AND b.execution='provider' AND b.settled_at IS NULL ORDER BY b.updated_at,b.id LIMIT 50")
	if err != nil {
		return err
	}
	var pending []batchOwner
	for rows.Next() {
		b, err := scanBatchOwner(rows)
		if err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, b := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := g.reconcileBatch(ctx, b); err != nil {
			log.Printf("retrying provider batch on a later reconciliation: %T", err)
			_, _ = g.db.ExecContext(ctx, "UPDATE batch_objects SET updated_at=now() WHERE id=$1 AND settled_at IS NULL", b.id)
		}
	}
	return nil
}
func (g *Gateway) reconcileBatch(ctx context.Context, b batchOwner) error {
	p, err := g.batchProvider(ctx, b.provider)
	if err != nil {
		return err
	}
	resp, err := g.batchCall(ctx, p, "GET", "batches", b.upstream, "", "", nil, "")
	if err != nil {
		return err
	}
	raw, err := readBatchResponse(resp, 4<<20)
	if err != nil {
		return err
	}
	body := parseObject(raw)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || body == nil {
		return errors.New("could not obtain provider batch status")
	}
	g.learnFailedPoll(ctx, p, b, body)
	if _, err = g.updateBatch(ctx, p, b, body); err != nil {
		return err
	}
	if terminalBatch(batchText(body["status"])) {
		return g.settleBatch(ctx, p, b, body)
	}
	return nil
}

func (g *Gateway) batchModelIndex(ctx context.Context, provider int) (map[string]int, error) {
	rows, err := g.db.QueryContext(ctx, `SELECT m.id,m.name,coalesce(substring(mp.endpoint FROM '/deployments/([^/?]+)'),''),coalesce(be.batch_deployment,'') FROM model_provider mp
 JOIN models m ON m.id=mp.model_id LEFT JOIN provider_model_batch_eligibility be ON be.model_id=m.id AND be.provider_id=mp.provider_id AND be.eligible
 WHERE mp.provider_id=$1 ORDER BY m.name`, provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	index := map[string]int{}
	for rows.Next() {
		var id int
		var name, endpoint, azureName string
		if err := rows.Scan(&id, &name, &endpoint, &azureName); err != nil {
			return nil, err
		}
		for _, v := range []string{name, endpoint, azureName} {
			if v != "" {
				index[strings.ToLower(v)] = id
			}
		}
	}
	return index, rows.Err()
}
func batchModelID(index map[string]int, name string) int {
	name = strings.ToLower(name)
	if m := index[name]; m != 0 {
		return m
	}
	longest, id := 0, 0
	for prefix, m := range index {
		if len(prefix) > longest && strings.HasPrefix(name, prefix) {
			longest, id = len(prefix), m
		}
	}
	return id
}
func batchTextSize(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	if raw[0] == '"' {
		return int64(utf8.RuneCountInString(batchText(raw)))
	}
	var parts []json.RawMessage
	_ = json.Unmarshal(raw, &parts)
	var n int64
	for _, part := range parts {
		o := parseObject(part)
		if o == nil {
			n += int64(utf8.RuneCountInString(batchText(part)))
		} else if len(o["text"]) > 0 && o["text"][0] == '"' {
			n += int64(utf8.RuneCountInString(batchText(o["text"])))
		} else {
			n += batchTextSize(o["content"])
		}
	}
	return n
}
func batchUsage(body object) usage {
	src := parseObject(body["usage"])
	if len(src) == 0 {
		src = parseObject(body["usageMetadata"])
	}
	u := ledgerCounts(capture{counts: normalize(src)})
	u["billed_requests"] = 1
	var n int64
	for _, s := range []string{"choices", "output"} {
		var items []object
		_ = json.Unmarshal(body[s], &items)
		for _, item := range items {
			if s == "output" {
				n += batchTextSize(item["content"])
			} else {
				m := parseObject(item["message"])
				if m == nil {
					m = parseObject(item["delta"])
				}
				n += batchTextSize(m["content"]) + int64(utf8.RuneCountInString(batchText(item["text"])))
			}
		}
	}
	if body["choices"] == nil && body["output"] == nil {
		n += batchTextSize(body["content"])
	}
	if n > 0 {
		u["billed_output_characters"] = n
	}
	var pages []json.RawMessage
	_ = json.Unmarshal(body["pages"], &pages)
	if len(pages) > 0 {
		u["billed_ocr_pages"] = int64(len(pages))
	}
	var queries int
	var items []object
	_ = json.Unmarshal(body["output"], &items)
	for _, item := range items {
		if t := batchText(item["type"]); t == "web_search" || t == "web_search_call" {
			var q []json.RawMessage
			_ = json.Unmarshal(parseObject(item["action"])["queries"], &q)
			queries += max(1, len(q))
		}
	}
	if queries > 0 {
		u["billed_search_queries"] = int64(queries)
		u["billed_search_prompts"] = 1
	}
	for _, key := range []string{"automatedReasoningPolicyUnits", "contentPolicyImageUnits", "contentPolicyUnits", "contextualGroundingPolicyUnits", "sensitiveInformationPolicyFreeUnits", "sensitiveInformationPolicyUnits", "topicPolicyUnits", "wordPolicyUnits"} {
		if n, ok := countField(src[key]).(int64); ok && n > 0 {
			u["billed_guardrail_"+key] = n
		}
	}
	return u
}

type batchUsageLine struct {
	Request string `json:"rid"`
	Model   int    `json:"mid"`
	Status  string `json:"status"`
	Error   string `json:"err"`
	Counts  usage  `json:"counts"`
}

func batchOutputLine(raw []byte, line int, owner int, models map[string]int, input map[string]string) (batchUsageLine, bool) {
	rec := parseObject(raw)
	if rec == nil {
		return batchUsageLine{}, false
	}
	resp := parseObject(rec["response"])
	body := parseObject(resp["body"])
	custom := batchText(rec["custom_id"])
	rid := custom
	if custom == "" {
		rid = "line-" + strconv.Itoa(line)
	}
	model := batchModelID(models, batchText(body["model"]))
	if model == 0 {
		model = batchModelID(models, input[custom])
	}
	status := "success"
	message := ""
	code, _ := strconv.Atoi(string(resp["status_code"]))
	if (rec["error"] != nil && string(rec["error"]) != "null") || code >= 400 {
		status = "error"
		if e := rec["error"]; len(e) > 0 && string(e) != "null" {
			message = truncateError(string(e))
		}
	}
	return batchUsageLine{fmt.Sprintf("batch-%d-%s", owner, rid), model, status, message, batchUsage(body)}, true
}
func (g *Gateway) writeBatchUsage(ctx context.Context, b batchOwner, lines []batchUsageLine) error {
	if len(lines) == 0 {
		return nil
	}
	payload, err := json.Marshal(lines)
	if err != nil {
		return err
	}
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A subsequent statement sees any token types inserted by concurrent settlements.
	_, err = tx.ExecContext(ctx, `INSERT INTO token_types(name,description) SELECT DISTINCT key,'' FROM jsonb_array_elements($1::jsonb) row,
 LATERAL jsonb_object_keys(row->'counts') key ORDER BY key ON CONFLICT(name) DO NOTHING`, string(payload))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `WITH quantities AS MATERIALIZED(
 SELECT DISTINCT ON(rid) * FROM jsonb_to_recordset($1::jsonb) AS l(rid text,mid int,status text,err text,counts jsonb) ORDER BY rid
 ), added AS(
 INSERT INTO log_entry(timestamp_request,timestamp_response,api_key_id,team_id,user_id,environment,privacy_level,provider_id,model_id,request_id,
 service_tier,result_status,error_message,settled_cost_micro_cents,cost_finalized)
 SELECT now(),now(),nullif($2::int,0),nullif($3::int,0),nullif($4::int,0),ak.environment,
 coalesce(nullif($5,'')::logging_enum,ak.log,'BILLING'::logging_enum),$6,nullif(q.mid,0),q.rid,'batch',q.status::result_status_enum,nullif(q.err,''),
 logos_price_usage(nullif(q.mid,0),$6,now(),'batch',CASE WHEN q.status='error' THEN q.counts-ARRAY['billed_requests','billed_input_characters','billed_input_pixels','billed_input_images','billed_input_video_milliseconds','billed_input_video_milliseconds_above_8s','billed_input_video_milliseconds_above_15s','billed_output_images','billed_output_pixels','billed_output_milliseconds','billed_output_milliseconds_1080p','billed_output_milliseconds_4k'] ELSE q.counts END),true
 FROM quantities q LEFT JOIN api_keys ak ON ak.id=$2
 ON CONFLICT(request_id) WHERE request_id IS NOT NULL DO NOTHING RETURNING id,request_id)
 INSERT INTO usage_tokens(log_entry_id,type_id,token_count)
 SELECT a.id,t.id,v.value::integer FROM added a JOIN quantities q ON q.rid=a.request_id
 CROSS JOIN LATERAL jsonb_each_text(q.counts) v JOIN token_types t ON t.name=v.key`, string(payload), b.key, b.team, b.user, b.level, b.provider)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (g *Gateway) settleBatch(parent context.Context, p batchProvider, b batchOwner, payload object) (err error) {
	leaseSeconds := batchSetting("LOGOS_BATCH_SETTLEMENT_LEASE_TTL_S", 1800)
	ctx, cancel := context.WithTimeout(parent, time.Duration(leaseSeconds)*time.Second)
	defer cancel()
	var lease time.Time
	err = g.db.QueryRowContext(ctx, `UPDATE batch_objects SET settlement_lease_expires_at=now()+make_interval(secs=>$2)
 WHERE id=$1 AND settled_at IS NULL AND (settlement_lease_expires_at IS NULL OR settlement_lease_expires_at<=now()) RETURNING settlement_lease_expires_at`, b.id, leaseSeconds).Scan(&lease)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			release, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			_, _ = g.db.ExecContext(release, "UPDATE batch_objects SET settlement_lease_expires_at=NULL WHERE id=$1 AND settlement_lease_expires_at=$2", b.id, lease)
		}
	}()
	id := batchText(payload["output_file_id"])
	if id == "" {
		id = batchText(payload["error_file_id"])
	}
	if id != "" {
		if err = g.readBatchOutput(ctx, p, b, payload, id); err != nil {
			return err
		}
	}
	_, err = g.db.ExecContext(ctx, "UPDATE batch_objects SET settled_at=now(),updated_at=now(),settlement_lease_expires_at=NULL WHERE id=$1 AND settlement_lease_expires_at=$2", b.id, lease)
	return err
}
func (g *Gateway) readBatchOutput(ctx context.Context, p batchProvider, b batchOwner, body object, output string) error {
	index, err := g.batchModelIndex(ctx, p.id)
	if err != nil {
		return err
	}
	input := map[string]string{}
	file := batchText(body["input_file_id"])
	if file == "" {
		file = b.inputFile
	}
	if file != "" {
		raw, err := g.batchContent(ctx, p, file)
		if err == nil {
			for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
				row := parseObject(line)
				input[batchText(row["custom_id"])] = batchText(parseObject(row["body"])["model"])
			}
		}
	}
	resp, err := g.batchCallWithTimeout(ctx, p, "GET", "files", output, "content", "", nil, "", 10*time.Minute)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("could not download batch output")
	}
	scan := bufio.NewScanner(resp.Body)
	scan.Buffer(make([]byte, 64<<10), batchSetting("LOGOS_MAX_BATCH_FILE_BYTES", 50<<20)+1)
	chunk := make([]batchUsageLine, 0, 500)
	lineNo := 0
	for scan.Scan() {
		raw := bytes.TrimSpace(scan.Bytes())
		if len(raw) == 0 {
			continue
		}
		lineNo++
		if row, ok := batchOutputLine(raw, lineNo, b.id, index, input); ok {
			chunk = append(chunk, row)
		}
		if len(chunk) == cap(chunk) {
			if err := g.writeBatchUsage(ctx, b, chunk); err != nil {
				return err
			}
			chunk = chunk[:0]
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	return g.writeBatchUsage(ctx, b, chunk)
}
