package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

// A rejected parameter on this route must not disable the model for future batches.
var unsupportedImageEndpoint = regexp.MustCompile(`^(?:(?:the )?(?:batch )?endpoint )?["']?/(?:v1/)?images/generations["']? is not supported\b`)

func isBatchRefusal(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if strings.Contains(lower, "invalid_deployment_type") || strings.Contains(lower, "batch") && strings.Contains(lower, "sku") {
		return true
	}
	if strings.Contains(lower, "/images/generations") {
		return unsupportedImageEndpoint.MatchString(lower)
	}
	return strings.Contains(lower, "globalbatch") || strings.Contains(lower, "batch") && strings.Contains(lower, "not supported")
}

func batchRefusalDetail(entry object) string {
	switch code := strings.ToLower(batchText(entry["code"])); code {
	case "invalid_deployment_type", "unsupported_batch_endpoint", "unsupported_endpoint":
		return truncateError(strings.TrimSpace(code + " " + batchText(entry["message"])))
	}
	return ""
}

func refusalReason(body object) string {
	entry := parseObject(body["error"])
	if detail := batchRefusalDetail(entry); detail != "" {
		return detail
	}
	message := batchText(entry["message"])
	if message == "" {
		raw := body["errors"]
		if envelope := parseObject(raw); envelope != nil {
			raw = envelope["data"]
		}
		var entries []json.RawMessage
		_ = json.Unmarshal(raw, &entries)
		var all []string
		for _, e := range entries {
			m := batchText(e)
			if m == "" {
				item := parseObject(e)
				if detail := batchRefusalDetail(item); detail != "" {
					return detail
				}
				m = batchText(item["message"])
			}
			if isBatchRefusal(m) {
				all = append(all, m)
			}
		}
		return truncateError(strings.Join(all, " "))
	}
	if isBatchRefusal(message) {
		return truncateError(message)
	}
	return ""
}
func (g *Gateway) learnBatchRefusal(ctx context.Context, p batchProvider, b batchOwner, reason string) {
	names := []string{}
	for _, n := range b.models {
		n = strings.ToLower(n)
		if strings.Contains(strings.ToLower(reason), n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		for _, n := range b.models {
			names = append(names, strings.ToLower(n))
		}
	}
	if len(names) == 0 {
		return
	}
	_, err := g.db.ExecContext(ctx, `INSERT INTO provider_model_batch_eligibility(provider_id,model_id,eligible,detail,checked_at,batch_deployment,source)
 SELECT mp.provider_id,mp.model_id,false,$3,now(),NULL,'refusal' FROM model_provider mp JOIN models m ON m.id=mp.model_id
 WHERE mp.provider_id=$1 AND lower(m.name)=ANY($2::text[]) ON CONFLICT(provider_id,model_id)
 DO UPDATE SET eligible=false,detail=excluded.detail,checked_at=now(),batch_deployment=NULL,batch_deployment_ids='[]'::jsonb,source='refusal'`, p.id, pq.Array(names), reason)
	if err != nil {
		log.Printf("batch model eligibility write failed: %T", err)
	}
}
func (g *Gateway) learnFailedPoll(ctx context.Context, p batchProvider, b batchOwner, body object) {
	reason := refusalReason(body)
	if reason == "" || batchText(body["status"]) != "failed" {
		return
	}
	input := batchText(body["input_file_id"])
	if input == "" {
		input = b.inputFile
	}
	if input == "" {
		return
	}
	file, err := scanBatchOwner(g.db.QueryRowContext(ctx, providerInputFileQuery, input, p.id))
	if err == nil {
		g.learnBatchRefusal(ctx, p, file, reason)
	}
}

func providerRequired(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("X-Logos-Batch-Execution")), "provider") || strings.TrimSpace(h.Get("X-Logos-Provider")) != ""
}

func (g *Gateway) recoverBatchRefusal(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy,
	arrived time.Time, p batchProvider, file batchOwner, reason string, creation []byte) (bool, error) {
	ctx := r.Context()
	ds, err := g.batchModels(ctx, k)
	if err != nil {
		return true, err
	}
	catalog := batchCatalog(ds, p.id)
	// The provider sent this refusal using the deployment names known before it
	// invalidated the capability. Keep the reverse mapping for this one rerun.
	reverse := make(map[string]batchModel, len(catalog))
	for name, d := range catalog {
		reverse[name] = d
		if d.azureName != "" {
			reverse[strings.ToLower(d.azureName)] = d
		}
	}
	g.learnBatchRefusal(ctx, p, file, reason)
	if providerRequired(r.Header) {
		return false, nil
	}
	raw, err := g.batchContent(ctx, p, file.upstream)
	if err != nil {
		return false, nil
	}
	canonical, err := rewriteBatch(raw, reverse, false)
	if err != nil {
		return false, nil
	}
	names, err := inspectBatchLines(canonical, nil)
	if err != nil || permitBatch(names, batchCatalog(ds, 0)) != nil {
		return false, nil
	}
	u := &batchUpload{filename: "batch-input.jsonl", media: "application/jsonl", content: canonical, models: slices.Clone(names)}
	return true, g.rerunCloudQueue(w, r, k, policy, arrived, u, creation)
}
