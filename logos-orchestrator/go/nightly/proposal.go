package nightly

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

const proposalInstruction = "Select one candidate ID to test next in a vLLM serving benchmark. Candidate and observation parameters are overrides of the baseline parameters. Choose settings that reduce median end-to-end request latency and keep p95 request latency at or below the same-round baseline. Throughput is informational. Use the measured configurations and remaining time to explore promising settings. Return only the JSON object containing the candidate ID."

func publicParameters(raw data) data {
	out := data{}
	for _, k := range variedKeys[:2] {
		if n, ok := whole(raw[k]); ok {
			out[k] = n
		}
	}
	if v := str(raw["kv_cache_dtype"]); slices.Contains([]string{"auto", "fp8", "fp8_e4m3", "fp8_e5m2", "turboquant_k8v4", "turboquant_4bit_nc", "turboquant_k3v4_nc", "turboquant_3bit_nc"}, v) {
		out["kv_cache_dtype"] = v
	}
	if v, ok := raw["enable_prefix_caching"].(bool); ok {
		out["enable_prefix_caching"] = v
	}
	if v, ok := raw["speculative_config"].(string); ok {
		if v == "" {
			out["speculative_config"] = "off"
		} else if v == ngram || len(v) <= 120 {
			var cfg data
			if decode([]byte(v), &cfg) == nil {
				if v == ngram {
					out["speculative_config"] = cfg
				} else if n, ok := whole(cfg["num_speculative_tokens"]); ok && (cfg["method"] == "mtp" || cfg["method"] == "qwen3_5_mtp") {
					out["speculative_config"] = data{"method": cfg["method"], "num_speculative_tokens": n}
				}
			}
		}
	}
	return out
}
func proposalBody(model string, opts, hist []data, limits data, remaining time.Duration) (data, string) {
	if len(hist) > 16 {
		hist = append([]data{hist[0]}, hist[len(hist)-15:]...)
	}
	options := []data{}
	ids := []int{}
	for i, o := range opts {
		options = append(options, data{"candidate_id": i, "parameters": publicParameters(o)})
		ids = append(ids, i)
	}
	observations := []data{}
	for _, o := range hist {
		v := data{"parameters": publicParameters(obj(o["parameters"]))}
		for _, k := range strings.Fields("median_latency_ms p95_latency_ms throughput ttft_ms tpot_ms") {
			if n, ok := number(o[k]); ok {
				v[k] = n
			}
		}
		for _, k := range []string{"eligible", "baseline"} {
			if b, ok := o[k].(bool); ok {
				v[k] = b
			}
		}
		if status := str(o["status"]); slices.Contains([]string{"success", "failed", "skipped"}, status) {
			v["status"] = status
		}
		observations = append(observations, v)
	}
	gpu := data{}
	for _, k := range []string{"gpu_count", "gpu_memory_bytes"} {
		if n, ok := whole(limits[k]); ok {
			gpu[k] = n
		}
	}
	blob, _ := json.Marshal(data{"candidates": options, "observations": observations, "baseline_parameters": publicParameters(obj(limits["current"])), "gpu_limits": gpu, "remaining_seconds": int(remaining.Seconds())})
	schema := data{"type": "object", "properties": data{"candidate_id": data{"type": "integer", "enum": ids}}, "required": []string{"candidate_id"}, "additionalProperties": false}
	return data{"model": model, "stream": false, "temperature": 0, "max_tokens": 32, "messages": []data{{"role": "system", "content": proposalInstruction}, {"role": "user", "content": string(blob)}}, "response_format": data{"type": "json_schema", "json_schema": data{"name": "benchmark_proposal", "strict": true, "schema": schema}}}, string(blob)
}
func choice(s string, n int) int {
	var p data
	if decode([]byte(s), &p) != nil || len(p) != 1 || !json.Valid([]byte(s)) {
		return -1
	}
	i, ok := whole(p["candidate_id"])
	if !ok || i < 0 || i >= int64(n) {
		return -1
	}
	return int(i)
}
func (a *API) cloudChoice(ctx context.Context, model, summary string, n int) int {
	base, e := url.Parse(strings.TrimRight(os.Getenv("LOGOS_INFERENCE_GATEWAY_URL"), "/"))
	if e != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Scheme != "http" && base.Scheme != "https" || a.Secret == "" {
		return -1
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/internal/nightly-proposal"
	b, _ := json.Marshal(data{"model": model, "instructions": proposalInstruction, "context": summary})
	r, e := http.NewRequestWithContext(ctx, "POST", base.String(), bytes.NewReader(b))
	if e != nil {
		return -1
	}
	r.Header.Set("Authorization", "Bearer "+a.Secret)
	r.Header.Set("Content-Type", "application/json")
	resp, e := benchmarkClient.Do(r)
	if e != nil {
		return -1
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return -1
	}
	bytes, e := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if e != nil || len(bytes) > 65536 {
		return -1
	}
	var msg struct{ Content []struct{ Type, Text string } }
	if json.Unmarshal(bytes, &msg) != nil {
		return -1
	}
	var s strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			s.WriteString(b.Text)
		}
	}
	return choice(s.String(), n)
}

type proposalResponse struct {
	h        http.Header
	code     int
	buf      bytes.Buffer
	overflow bool
}

func (p *proposalResponse) Header() http.Header  { return p.h }
func (p *proposalResponse) WriteHeader(code int) { p.code = code }
func (p *proposalResponse) Write(b []byte) (int, error) {
	if p.buf.Len()+len(b) > 65536 {
		p.overflow = true
		return 0, errors.New("oversize proposal")
	}
	return p.buf.Write(b)
}
func (a *API) choose(ctx context.Context, excluded int64, opts, hist []data, limits data, remaining time.Duration) int {
	if len(opts) < 2 || remaining < time.Second {
		return -1
	}
	ctx, cancel := context.WithTimeout(ctx, min(10*time.Second, remaining))
	defer cancel()
	var mode string
	var name sql.NullString
	e := a.DB.QueryRowContext(ctx, "SELECT mode,model FROM agent_inference_settings WHERE id=1").Scan(&mode, &name)
	if errors.Is(e, sql.ErrNoRows) || e == nil && mode == "local" && !name.Valid {
		mode = "local"
		name = sql.NullString{String: "Qwen/Qwen2.5-Coder-14B-Instruct-AWQ", Valid: true}
	} else if e != nil {
		return -1
	}
	body, summary := proposalBody(name.String, opts, hist, limits, remaining)
	if mode == "cloud" {
		return a.cloudChoice(ctx, name.String, summary, len(opts))
	}
	if a.Inference == nil || a.Registry == nil || mode != "local" {
		return -1
	}
	keys := identity.Postgres{DB: a.DB}
	id, e := keys.ActiveAgentID(ctx)
	if e != nil {
		return -1
	}
	owner, e := keys.Agent(ctx, id)
	if e != nil {
		return -1
	}
	rows, e := a.DB.QueryContext(ctx, identity.EffectiveDeploymentsSQL+`SELECT DISTINCT m.id,p.id FROM effective_deployments d JOIN providers p ON p.id=d.provider_id JOIN models m ON m.id=d.model_id WHERE p.provider_type='logosnode' AND m.name=$2 ORDER BY p.id,m.id`, id, name.String)
	if e != nil {
		return -1
	}
	var links []placement
	for rows.Next() {
		var link placement
		if e = rows.Scan(&link.pair, &link.provider); e != nil {
			rows.Close()
			return -1
		}
		links = append(links, link)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return -1
	}
	for _, link := range links {
		if !a.Registry.CanProposeNightly(excluded, link.provider, name.String) {
			continue
		}
		raw, _ := json.Marshal(body)
		r, e := http.NewRequestWithContext(protocols.WithJobModel(ctx, link.pair), "POST", "http://local/v1/chat/completions", bytes.NewReader(raw))
		if e != nil {
			return -1
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/%d", link.pair, link.provider))
		w := proposalResponse{h: make(http.Header)}
		a.Inference.ServeJob(&w, r, owner)
		if w.overflow || w.code != 200 && w.code != 0 {
			return -1
		}
		var resp struct {
			Choices []struct{ Message struct{ Content string } }
		}
		if json.Unmarshal(w.buf.Bytes(), &resp) != nil || len(resp.Choices) == 0 {
			return -1
		}
		return choice(resp.Choices[0].Message.Content, len(opts))
	}
	return -1
}
