package discovery

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"logos.local/orchestrator/gatewayclient"
)

const imageOperation = "images/generations"

type probeState struct {
	IDs               []string
	Preferred, Source string
	Checked           time.Time
	Eligible          bool
	Detail            string
}

// A local operation exclusion predates image probes and carries no provider evidence.
func (p probeState) localImageExclusion(deps []deployment) bool {
	if strings.Contains(p.Detail, "The Batch API does not run "+imageOperation+" requests.") {
		return true
	}
	if len(deps) == 0 || !strings.HasPrefix(p.Detail, "unsupported operation") {
		return false
	}
	op, _ := azureOperation(deps[0].Model)
	return op == imageOperation
}

func (p probeState) due(deps []deployment, now time.Time, ttl time.Duration) bool {
	if p.Source != "probe" || p.Checked.IsZero() || !now.Before(p.Checked.Add(ttl)) || p.localImageExclusion(deps) {
		return true
	}
	available := map[string]bool{}
	for _, d := range deps {
		available[d.ID] = true
		stamp, ok := d.Updated.(float64)
		if !ok {
			stamp, _ = d.Created.(float64)
		}
		if stamp > 0 && stamp > float64(p.Checked.UnixNano())/1e9 {
			return true
		}
	}
	if !p.Eligible {
		return false
	}
	return len(p.IDs) == 0 || slices.ContainsFunc(p.IDs, func(id string) bool { return !available[id] })
}

func probeInput(id, op string) []byte {
	body := map[string]any{"model": id}
	switch op {
	case imageOperation:
		// Omit the required prompt so a late cancellation cannot generate an image.
	case "embeddings":
		body["input"] = "ping"
	case "responses":
		body["input"] = "ping"
		body["max_output_tokens"] = 16
	case "chat/completions":
		body["messages"] = []map[string]string{{"role": "user", "content": "ping"}}
		body["max_completion_tokens"] = 16
	default:
		return nil
	}
	raw, _ := json.Marshal(map[string]any{"custom_id": "logos-batch-probe", "method": "POST", "url": "/" + op, "body": body})
	return append(raw, '\n')
}

func validResource(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 256 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

type probeReply struct {
	ID, Status    string
	Error, Errors any
	Counts        json.RawMessage `json:"request_counts"`
}

func (s *Service) batchCall(ctx context.Context, p provider, method, path, media string, body []byte) (probeReply, int) {
	var reply probeReply
	u, err := checkedURL(p.URL, true)
	if err != nil {
		return reply, 0
	}
	u.Path = "/openai/v1/" + path
	u.RawPath = ""
	if v := os.Getenv("LOGOS_AZURE_BATCH_API_VERSION"); v != "" {
		u.Path = "/openai/" + path
		u.RawQuery = url.Values{"api-version": {v}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return reply, 0
	}
	req.Header.Set("Api-Key", p.Key)
	if media != "" {
		req.Header.Set("Content-Type", media)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return reply, 0
	}
	defer resp.Body.Close()
	if resp.ContentLength != 0 {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &reply) != nil {
			return probeReply{}, resp.StatusCode
		}
	}
	return reply, resp.StatusCode
}

type verdict int

const (
	unknown verdict = iota
	accepted
	rejected
)

func (r probeReply) problems() []any {
	raw := r.Errors
	if envelope, ok := raw.(map[string]any); ok {
		raw = envelope["data"]
	}
	entries, ok := raw.([]any)
	if !ok && raw != nil {
		entries = []any{raw}
	}
	if r.Error != nil {
		entries = append(entries, r.Error)
	}
	return entries
}

// A parameter error can name the image endpoint without rejecting the endpoint itself.
var unsupportedImageEndpoint = regexp.MustCompile(`^(?:(?:the )?(?:batch )?endpoint )?["']?/(?:v1/)?images/generations["']? is not supported\b`)

func batchRefusal(problem any) bool {
	message, _ := problem.(string)
	if entry, ok := problem.(map[string]any); ok {
		code, _ := entry["code"].(string)
		switch strings.ToLower(code) {
		case "invalid_deployment_type", "unsupported_batch_endpoint", "unsupported_endpoint":
			return true
		}
		message, _ = entry["message"].(string)
	}
	lower := strings.ToLower(strings.TrimSpace(message))
	if strings.Contains(lower, "invalid_deployment_type") || strings.Contains(lower, "batch") && strings.Contains(lower, "sku") {
		return true
	}
	if strings.Contains(lower, "/"+imageOperation) {
		return unsupportedImageEndpoint.MatchString(lower)
	}
	return strings.Contains(lower, "globalbatch") || strings.Contains(lower, "batch") && strings.Contains(lower, "not supported")
}

func (r probeReply) imageResult(code int) (verdict, string) {
	problems := r.problems()
	if (code == 400 || code == 422 || r.Status == "failed") && slices.ContainsFunc(problems, batchRefusal) {
		return rejected, "unsupported batch deployment or image endpoint"
	}
	if code >= 200 && code < 300 && validResource(r.ID) && len(problems) == 0 {
		switch r.Status {
		case "in_progress", "finalizing", "completed":
			var counts struct{ Failed int }
			if len(r.Counts) == 0 || json.Unmarshal(r.Counts, &counts) == nil && counts.Failed == 0 {
				return accepted, "accepted"
			}
		}
	}
	return unknown, fmt.Sprintf("image batch unconfirmed HTTP %d", code)
}

func (s *Service) probeDeployment(ctx context.Context, p provider, id, op string) (verdict, string) {
	line := probeInput(id, op)
	if line == nil {
		return rejected, "unsupported operation"
	}
	admitted := func() bool {
		return gatewayclient.ProviderSpend(ctx, s.client, os.Getenv("LOGOS_INFERENCE_GATEWAY_URL"), s.secret, p.ID) == 204
	}
	if !admitted() {
		return unknown, "upload admission unavailable"
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("purpose", "batch"); err != nil {
		return unknown, "invalid probe"
	}
	file, err := form.CreateFormFile("file", "logos-batch-probe.jsonl")
	if err != nil {
		return unknown, "invalid probe"
	}
	if _, err = file.Write(line); err != nil {
		return unknown, "invalid probe"
	}
	if err = form.Close(); err != nil {
		return unknown, "invalid probe"
	}
	upload, code := s.batchCall(ctx, p, "POST", "files", form.FormDataContentType(), body.Bytes())
	if op == imageOperation && code >= 400 {
		return upload.imageResult(code)
	}
	if code < 200 || code >= 300 || !validResource(upload.ID) {
		return unknown, fmt.Sprintf("upload HTTP %d", code)
	}
	defer s.cleanupProbe(ctx, p, "DELETE", "files/"+upload.ID)
	if !admitted() {
		return unknown, "creation admission unavailable"
	}
	return s.createProbe(ctx, p, upload.ID, op)
}

// Cleanup must remain possible after cancellation or a spend denial.
func (s *Service) cleanupProbe(ctx context.Context, p provider, method, path string) {
	stopCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	_, code := s.batchCall(stopCtx, p, method, path, "", nil)
	if code < 200 || code >= 300 {
		log.Printf("batch probe cleanup for provider ID %d returned HTTP %d", p.ID, code)
	}
}

func (s *Service) createProbe(ctx context.Context, p provider, fileID, op string) (verdict, string) {
	payload, _ := json.Marshal(map[string]any{"input_file_id": fileID, "endpoint": "/" + op, "completion_window": "24h", "metadata": map[string]string{"purpose": "logos batch support probe"}})
	batch, code := s.batchCall(ctx, p, "POST", "batches", "application/json", payload)
	created := code >= 200 && code < 300 && validResource(batch.ID)
	if created {
		defer s.cleanupProbe(ctx, p, "POST", "batches/"+batch.ID+"/cancel")
	}
	if op == imageOperation {
		// Poll once. A pending validation stays inconclusive until the next sync.
		if created && batch.Status == "validating" && len(batch.problems()) == 0 {
			poll, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			batch, code = s.batchCall(poll, p, "GET", "batches/"+batch.ID, "", nil)
		}
		return batch.imageResult(code)
	}
	problems := batch.problems()
	if created && len(problems) == 0 {
		return accepted, "accepted"
	}
	if code >= 400 && code < 500 && slices.ContainsFunc(problems, batchRefusal) {
		return rejected, "unsupported batch deployment"
	}
	return unknown, fmt.Sprintf("creation HTTP %d", code)
}

func (s *Service) probeCatalog(ctx context.Context, tx *sql.Tx, p provider, deps []deployment, batch map[string]bool) (map[string]probeState, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.name,e.eligible,coalesce(e.batch_deployment,''),coalesce(e.batch_deployment_ids,'[]'),e.checked_at,coalesce(e.source,''),coalesce(e.detail,'') FROM provider_model_batch_eligibility e JOIN models m ON m.id=e.model_id WHERE e.provider_id=$1`, p.ID)
	if err != nil {
		return nil, err
	}
	known := map[string]probeState{}
	for rows.Next() {
		var name string
		var v probeState
		var raw []byte
		var checked sql.NullTime
		if err = rows.Scan(&name, &v.Eligible, &v.Preferred, &raw, &checked, &v.Source, &v.Detail); err != nil {
			rows.Close()
			return nil, err
		}
		if err = json.Unmarshal(raw, &v.IDs); err != nil {
			rows.Close()
			return nil, err
		}
		if v.Preferred != "" && !slices.Contains(v.IDs, v.Preferred) {
			v.IDs = append(v.IDs, v.Preferred)
		}
		v.Checked = checked.Time
		known[name] = v
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	groups := map[string][]deployment{}
	for _, d := range deps {
		if safeName(d.ID) && safeName(d.Model) && (d.Status == "" || strings.EqualFold(d.Status, "succeeded")) {
			groups[d.Model] = append(groups[d.Model], d)
		}
	}
	out := map[string]probeState{}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		prior := known[name]
		now := time.Now().UTC()
		if !prior.due(groups[name], now, s.probeTTL) {
			continue
		}
		op, _ := azureOperation(name)
		v := probeState{Checked: now, IDs: []string{}}
		inconclusive := false
		var details []string
		for _, d := range groups[name] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			result, detail := s.probeDeployment(ctx, p, d.ID, op)
			details = append(details, detail)
			if result == unknown {
				inconclusive = true
			}
			if result == accepted || result == unknown && prior.Eligible && slices.Contains(prior.IDs, d.ID) {
				v.IDs = append(v.IDs, d.ID)
			}
		}
		if inconclusive && len(v.IDs) == 0 && !prior.Eligible {
			continue
		}
		if inconclusive {
			v.Checked = now.Add(-s.probeTTL)
		}
		slices.Sort(v.IDs)
		v.IDs = slices.Compact(v.IDs)
		v.Eligible = len(v.IDs) > 0
		if v.Eligible {
			v.Preferred = v.IDs[0]
			if slices.Contains(v.IDs, prior.Preferred) {
				v.Preferred = prior.Preferred
			}
		}
		for _, id := range prior.IDs {
			delete(batch, id)
		}
		for _, id := range v.IDs {
			batch[id] = true
		}
		detail := strings.Join(details, ", ")
		v.Detail = detail[:min(len(detail), 500)]
		out[name] = v
	}
	return out, nil
}

func saveProbes(ctx context.Context, tx *sql.Tx, p provider, states map[string]probeState) error {
	for _, name := range slices.Sorted(maps.Keys(states)) {
		// A rejected eligibility row must not discard the interactive catalog
		// or the valid results for other models in this refresh.
		if _, err := tx.ExecContext(ctx, "SAVEPOINT batch_probe"); err != nil {
			return err
		}
		v := states[name]
		ids, _ := json.Marshal(v.IDs)
		_, err := tx.ExecContext(ctx, `INSERT INTO provider_model_batch_eligibility(provider_id,model_id,eligible,detail,checked_at,batch_deployment,batch_deployment_ids,source)
 SELECT $1,mp.model_id,$3,$4,$5,nullif($6,''),$7::jsonb,'probe' FROM model_provider mp JOIN models m ON m.id=mp.model_id WHERE mp.provider_id=$1 AND m.name=$2
 ON CONFLICT(provider_id,model_id) DO UPDATE SET eligible=excluded.eligible,detail=excluded.detail,checked_at=excluded.checked_at,batch_deployment=excluded.batch_deployment,batch_deployment_ids=excluded.batch_deployment_ids,source='probe'`, p.ID, name, v.Eligible, v.Detail, v.Checked, v.Preferred, string(ids))
		if err != nil {
			if err := recoverProbeWrite(ctx, tx, p.ID, name, string(ids), err); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT batch_probe"); err != nil {
			return err
		}
	}
	return nil
}

func recoverProbeWrite(ctx context.Context, tx *sql.Tx, providerID int64, model, acceptedIDs string, cause error) error {
	// Limit recovery to data exceptions and check violations. Schema,
	// permission and transaction failures must still abort the refresh.
	var dbErr *pq.Error
	if !errors.As(cause, &dbErr) || (dbErr.Code.Class() != "22" && dbErr.Code != "23514") {
		return cause
	}
	if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT batch_probe"); err != nil {
		return err
	}
	// The gateway trusts confirmed targets without a TTL. Never leave a
	// retired target eligible. Keep refusals and still-confirmed targets.
	_, err := tx.ExecContext(ctx, `DELETE FROM provider_model_batch_eligibility e
        USING model_provider mp JOIN models m ON m.id=mp.model_id
        WHERE e.model_id=mp.model_id AND e.provider_id=mp.provider_id
          AND mp.provider_id=$1 AND m.name=$2
          AND e.source='probe' AND e.eligible AND NOT ($3::jsonb ? e.batch_deployment)`,
		providerID, model, acceptedIDs)
	if err != nil {
		return err
	}
	log.Printf("Batch eligibility write rejected (SQLSTATE %s), retaining the interactive catalog", dbErr.Code)
	return nil
}
