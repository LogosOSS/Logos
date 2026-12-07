package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const proposalTargetSQL = `SELECT p.id,p.base_url,coalesce(nullif(mp.api_key,''),p.api_key,'')
 FROM agent_inference_settings s JOIN models m ON m.id=s.model_id AND m.name=s.model
 JOIN providers p ON p.id=s.provider_id AND p.base_url=s.provider_base_url
 JOIN model_provider mp ON mp.provider_id=p.id AND mp.model_id=m.id
 WHERE s.id=1 AND s.mode='cloud' AND m.name=$1 AND p.provider_type='cloud' AND p.cloud_provider_type='logos'
	AND ((lower(btrim(coalesce(p.auth_name,'')))='' AND coalesce(p.auth_format,'')='')
	     OR (lower(btrim(coalesce(p.auth_name,''))) IN ('','authorization') AND p.auth_format='Bearer {}'))`

type nightlyInput struct {
	Model                 string
	Instructions, Context *string
}

func (g *Gateway) nightlyProposal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reject(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !internalBearer(r) {
		reject(w, "Invalid internal authorization", http.StatusUnauthorized)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		reject(w, "Expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		reject(w, "Nightly proposal request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	var input nightlyInput
	if err != nil || json.Unmarshal(raw, &input) != nil || strings.TrimSpace(input.Model) == "" || utf8.RuneCountInString(input.Model) > 200 || input.Instructions == nil || input.Context == nil {
		reject(w, "Invalid Nightly proposal request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var provider int
	var base, key string
	err = g.db.QueryRowContext(ctx, proposalTargetSQL, input.Model).Scan(&provider, &base, &key)
	target, ok := agentTarget(base)
	if err != nil || !ok || !agentOperatingKey.MatchString(key) {
		reject(w, "Agent relay is unavailable", http.StatusServiceUnavailable)
		return
	}
	if denied := g.admission.checkProviderCap(ctx, provider); denied != nil {
		reject(w, denied.message, denied.status)
		return
	}
	if !g.acquireAgentRelay(w) {
		return
	}
	defer g.releaseAgentRelay()
	body, _ := json.Marshal(map[string]any{
		"model": input.Model, "system": *input.Instructions, "messages": []map[string]string{{"role": "user", "content": *input.Context}},
		"stream": false, "temperature": 0, "max_tokens": 256,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		reject(w, "Agent relay is unavailable", http.StatusServiceUnavailable)
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", configured("LOGOS_ANTHROPIC_VERSION", "2023-06-01"))
	resp, err := g.client.Do(req)
	if err != nil {
		reject(w, "Agent relay is unavailable", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reject(w, "Agent relay is unavailable", http.StatusServiceUnavailable)
		return
	}
	const limit = 64 << 10
	content, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(content) > limit {
		reject(w, "Agent relay is unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(content)
}
