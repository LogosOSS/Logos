package main

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

func TestDirectBatchImagesUseTheServedModelAndRequestSize(t *testing.T) {
	models := batchModels{primary: map[string]int{"fixture-batch": 42}, canonical: map[int]string{42: "gpt-image-1.5"}}
	custom := strings.Repeat("x", 1025)
	raw := []byte(`{"custom_id":"` + custom + `","response":{"status_code":200,"body":{"data":[{"b64_json":"` +
		strings.Repeat("A", jsonCaptureLimit) + `"},{"url":"https://example.com/image","size":"2x3"}],"usage":{"output_tokens":5}}}}`)
	for _, path := range []string{"/v1/images/generations", "/images/generations"} {
		meta := batchRequestMetadata(parseObject([]byte(`{"url":"` + path + `","body":{"model":"fixture-batch","size":"4x4"}}`)))
		line, ok := batchOutputLine(raw, 1, 2, models, map[string]batchRequestUsage{custom: meta})
		if !ok || line.Model != 42 || line.Tool != nil || line.Request != "batch-2-"+custom ||
			line.Counts["completion_image_tokens"] != 5 || line.Counts["image_generation_request"] != 1 ||
			line.Counts["billed_output_images"] != 2 || line.Counts["billed_output_pixels"] != 22 {
			t.Fatalf("%s: %+v", path, line)
		}
	}
}

func TestBatchSettlesImageMeasurementsAndKeepsUnknownPrice(t *testing.T) {
	db := queueTestDatabase(t)
	g := Gateway{db: db}
	ctx := t.Context()
	name := queueID("batch-image")
	var model int
	if err := db.QueryRowContext(ctx, "INSERT INTO models(name) VALUES($1) RETURNING id", name).Scan(&model); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DELETE FROM models WHERE id=$1", model) })
	if _, err := db.ExecContext(ctx, `INSERT INTO token_types(name)
		VALUES('billed_input_uncached'),('billed_output_image_tokens') ON CONFLICT(name) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO token_prices(type_id,model_id,provider_id,unit,service_tier,valid_from,price_per_k_unit)
		SELECT id,$1,501,'token','batch','2025-01-01',CASE name WHEN 'billed_input_uncached' THEN 0 ELSE 100000 END
		FROM token_types WHERE name IN ('billed_input_uncached','billed_output_image_tokens')`, model); err != nil {
		t.Fatal(err)
	}
	owner := batchOwner{provider: 501, key: 501, team: 501}
	for _, tc := range []struct {
		name      string
		tool      string
		knownZero bool
	}{
		{"reported zero", `{"input_tokens":0,"output_tokens":0}`, true},
		{"missing output count", `{"input_tokens":0}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := queueID("image-result")
			raw := []byte(`{"custom_id":"` + id + `","response":{"status_code":200,"body":{"model":"chat",
				"usage":{"input_tokens":1},"output":[{"type":"image_generation_call"}],
				"tool_usage":{"image_gen":` + tc.tool + `}}}}`)
			models := batchModels{primary: map[string]int{"chat": model}, image: map[string]int{"tool": model}}
			input := map[string]batchRequestUsage{id: {op: "responses", imageModels: []string{"tool"}}}
			line, ok := batchOutputLine(raw, 1, 1, models, input)
			if !ok {
				t.Fatal("invalid provider result")
			}
			t.Cleanup(func() { _, _ = db.Exec("DELETE FROM log_entry WHERE request_id=$1", line.Request) })
			for range 2 {
				if err := g.writeBatchUsage(ctx, owner, []batchUsageLine{line}); err != nil {
					t.Fatal(err)
				}
			}
			var cost, visible sql.NullInt64
			var issue sql.NullString
			var toolModel, recorded int
			var quantities []byte
			if err := db.QueryRowContext(ctx, `SELECT le.settled_cost_micro_cents,c.cost_micro_cents,
				le.classification_statistics #>> '{billing,issue}', (le.classification_statistics #>> '{billing,image_tool,model_id}')::integer,
				le.classification_statistics #> '{billing,image_tool,quantities}',
				(SELECT count(*) FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
				 WHERE ut.log_entry_id=le.id AND tt.name='prompt_tokens' AND ut.token_count=1)
				FROM log_entry le JOIN log_entry_cost c ON c.log_entry_id=le.id
				WHERE le.request_id=$1 AND le.cost_finalized`, line.Request).Scan(&cost, &visible, &issue, &toolModel, &quantities, &recorded); err != nil {
				t.Fatal(err)
			}
			var counts usage
			if err := json.Unmarshal(quantities, &counts); err != nil {
				t.Fatal(err)
			}
			inputCount, hasInput := counts["prompt_tokens"]
			outputCount, hasOutput := counts["completion_tokens"]
			if toolModel != model || recorded != 1 || !hasInput || inputCount != 0 || hasOutput != tc.knownZero || outputCount != 0 {
				t.Fatalf("tool model=%d, counts=%s, primary input rows=%d", toolModel, quantities, recorded)
			}
			if cost != visible || cost.Valid != tc.knownZero || cost.Int64 != 0 || issue.Valid == tc.knownZero || (issue.Valid && issue.String != "unknown_price") {
				t.Fatalf("settled=%v visible=%v issue=%v", cost, visible, issue)
			}
		})
	}
}
