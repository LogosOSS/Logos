package nightly

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type replaySample struct {
	ID                  int64
	Reason, Native      string
	Tokens, Prompt      int64
	Budget              int64
	Latency, TTFT, Last float64
	Content             bool
}

func (s replaySample) details() data {
	out := data{"source_log_id": s.ID, "finish_reason": s.Reason, "output_tokens": s.Tokens, "latency_ms": s.Latency * 1000, "output_tokens_per_second": float64(s.Tokens) / s.Latency, "ttft_ms": nil}
	if s.Content {
		out["ttft_ms"] = s.TTFT * 1000
	}
	if s.Native != "" {
		out["native_finish_reason"] = s.Native
	}
	if s.Budget > 0 {
		out["fixed_output_budget"] = s.Budget
	}
	return out
}

type replayParser struct {
	sample             replaySample
	messages, terminal bool
	limit              int64
	fixed              bool
}

func (p *replayParser) reject(why string) error {
	return fmt.Errorf("Frozen response source_log_id=%d: %s", p.sample.ID, why)
}
func (p *replayParser) observe(raw string, elapsed float64) error {
	if p.terminal {
		return nil
	}
	if raw == "[DONE]" {
		p.terminal = true
		return nil
	}
	var e data
	if decode([]byte(raw), &e) != nil || e == nil {
		return p.reject("invalid stream event")
	}
	if e["error"] != nil || e["type"] == "error" {
		return p.reject("the stream reported an inference error")
	}
	content := false
	usage := func(value any, input, output string) {
		m := obj(value)
		if x, ok := whole(m[input]); ok && x >= 0 {
			p.sample.Prompt = x
		}
		if _, present := m[output]; present {
			p.sample.Tokens = -1
			if x, ok := whole(m[output]); ok && x >= 0 {
				p.sample.Tokens = x
			}
		}
	}
	if p.messages {
		switch e["type"] {
		case "message_stop":
			p.terminal = true
		case "message_start":
			usage(sub(e, "message", "usage"), "input_tokens", "output_tokens")
			p.sample.Tokens = -1
		case "message_delta":
			if s := str(sub(e, "delta", "stop_reason")); s != "" {
				p.sample.Native = s
			}
			usage(e["usage"], "input_tokens", "output_tokens")
		case "content_block_start", "content_block_delta":
			v := obj(e["delta"])
			if e["type"] == "content_block_start" {
				v = obj(e["content_block"])
			}
			content = str(v["text"]) != "" || str(v["thinking"]) != "" || v["type"] == "tool_use" || v["type"] == "input_json_delta" && str(v["partial_json"]) != ""
		}
	} else {
		usage(e["usage"], "prompt_tokens", "completion_tokens")
		for _, c := range arr(e["choices"]) {
			r := obj(c)
			if n, ok := whole(r["index"]); ok && n != 0 {
				continue
			}
			if s := str(r["finish_reason"]); s != "" {
				p.sample.Reason = s
			}
			d := obj(r["delta"])
			content = content || str(d["content"]) != "" || str(d["reasoning_content"]) != "" || len(arr(d["tool_calls"])) > 0 || d["function_call"] != nil
		}
	}
	if content {
		if !p.sample.Content {
			p.sample.TTFT = elapsed
			p.sample.Content = true
		}
		p.sample.Last = elapsed
	}
	return nil
}
func (p *replayParser) finish() error {
	if p.messages {
		p.sample.Reason = p.sample.Native
		switch p.sample.Native {
		case "end_turn", "stop_sequence":
			p.sample.Reason = "stop"
		case "tool_use":
			p.sample.Reason = "tool_calls"
		case "max_tokens":
			p.sample.Reason = "length"
		}
	}
	if !p.terminal {
		return p.reject("the stream ended without its terminal event")
	}
	budget := p.sample.Reason == "length" && p.limit > 0 && p.sample.Tokens == p.limit
	if p.sample.Reason == "length" && !budget {
		return p.reject("the response hit an output/context limit without completing an explicit token budget")
	}
	if !budget && !slices.Contains([]string{"stop", "tool_calls", "function_call"}, p.sample.Reason) {
		return p.reject("the response did not report a supported completion reason")
	}
	if p.sample.Tokens < 0 {
		return p.reject("the response omitted valid output token usage")
	}
	if budget && p.fixed {
		p.sample.Budget = p.limit
	}
	return nil
}
func replayOne(ctx context.Context, base, model string, h http.Header, row data) (replaySample, error) {
	var sample replaySample
	id, ok := whole(row["source_log_id"])
	if !ok {
		return sample, errors.New("Frozen input has an invalid source log ID")
	}
	op := str(row["operation"])
	if op == "" {
		op = "chat/completions"
	}
	if op != "chat/completions" && op != "messages" {
		return sample, bad("Unsupported frozen request operation")
	}
	body := maps.Clone(obj(row["body"]))
	if body == nil {
		return sample, bad("Frozen input must contain a request body")
	}
	body["model"], body["stream"] = model, true
	if op == "chat/completions" {
		body["stream_options"] = data{"include_usage": true}
	}
	raw, e := json.Marshal(body)
	if e != nil {
		return sample, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", apiOperation(base, op), bytes.NewReader(raw))
	if e != nil {
		return sample, e
	}
	req.Header = h.Clone()
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	res, e := benchmarkClient.Do(req)
	if e != nil {
		return sample, errors.New("Frozen input transport failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return sample, fmt.Errorf("Frozen input inference endpoint returned HTTP %d", res.StatusCode)
	}
	limit := body["max_completion_tokens"]
	if limit == nil {
		limit = body["max_tokens"]
	}
	tokens, _ := whole(limit)
	p := replayParser{sample: replaySample{ID: id, Tokens: -1}, messages: op == "messages", limit: tokens, fixed: body["ignore_eos"] == true}
	reader := &io.LimitedReader{R: res.Body, N: 64 << 20}
	scan := bufio.NewScanner(reader)
	scan.Buffer(make([]byte, 8192), 8<<20)
	for scan.Scan() {
		if line, ok := strings.CutPrefix(scan.Text(), "data:"); ok {
			if e = p.observe(strings.TrimSpace(line), time.Since(start).Seconds()); e != nil {
				return sample, e
			}
		}
	}
	if scan.Err() != nil || reader.N == 0 {
		return sample, p.reject("incomplete or oversized event stream")
	}
	p.sample.Latency = time.Since(start).Seconds()
	return p.sample, p.finish()
}

func distribution(values []float64) data {
	if len(values) == 0 {
		return data{"successful": data{"mean": nil, "max": nil, "percentiles": data{}}}
	}
	slices.Sort(values)
	sum := 0.0
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))
	q := data{}
	for name, fraction := range map[string]float64{"p001": 0.001, "p01": 0.01, "p05": 0.05, "p10": 0.1, "p25": 0.25, "p50": 0.5, "p75": 0.75, "p90": 0.9, "p95": 0.95, "p99": 0.99, "p999": 0.999} {
		// GuideLLM uses the first sample whose empirical cumulative probability reaches the requested percentile.
		q[name] = values[max(0, int(math.Ceil(float64(len(values))*fraction))-1)]
	}
	return data{"successful": data{"mean": mean, "min": values[0], "max": values[len(values)-1], "percentiles": q}}
}
func frozenReport(ctx context.Context, base, model string, h http.Header, s runSettings, rows []data) (data, error) {
	if len(rows) != s.Samples || len(rows) == 0 {
		return nil, bad("Frozen inputs must match the declared number of requests")
	}
	ids := map[int64]bool{}
	for _, row := range rows {
		id, ok := whole(row["source_log_id"])
		if !ok || ids[id] {
			return nil, bad("Frozen inputs must contain distinct source log IDs")
		}
		ids[id] = true
	}
	ctx, stop := context.WithTimeout(ctx, 2*time.Hour)
	defer stop()
	workers := 1
	if s.Profile == "concurrent" {
		workers = s.Concurrency
	}
	samples := make([]replaySample, len(rows))
	start := time.Now()
	indices := make(chan int)
	var wg sync.WaitGroup
	first := make(chan error, 1)
	for range min(workers, len(rows)) {
		wg.Go(func() {
			for i := range indices {
				if ctx.Err() != nil {
					return
				}
				v, e := replayOne(ctx, base, model, h, rows[i])
				if e != nil {
					select {
					case first <- e:
					default:
					}
					stop()
					return
				}
				samples[i] = v
			}
		})
	}
	for i := range rows {
		select {
		case indices <- i:
		case <-ctx.Done():
		}
	}
	close(indices)
	wg.Wait()
	select {
	case e := <-first:
		return nil, e
	default:
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	end := time.Now()
	series := map[string][]float64{}
	details := make([]data, len(rows))
	for i, v := range samples {
		details[i] = v.details()
		series["request_latency"] = append(series["request_latency"], v.Latency)
		series["request_latency_ms"] = append(series["request_latency_ms"], v.Latency*1000)
		series["output_tokens_per_second"] = append(series["output_tokens_per_second"], float64(v.Tokens)/v.Latency)
		if v.Content {
			series["time_to_first_token_ms"] = append(series["time_to_first_token_ms"], v.TTFT*1000)
		}
		if v.Tokens > 0 {
			last := v.Last
			if !v.Content {
				last = v.Latency
			}
			series["time_per_output_token_ms"] = append(series["time_per_output_token_ms"], last*1000/float64(v.Tokens))
		}
	}
	metrics := data{"request_totals": data{"total": len(rows), "successful": len(rows), "incomplete": 0, "errored": 0}, "replay_samples": details}
	for _, k := range []string{"request_latency", "request_latency_ms", "output_tokens_per_second", "time_to_first_token_ms", "time_per_output_token_ms"} {
		metrics[k] = distribution(series[k])
	}
	metrics["aggregate_output_tokens_per_second"] = sub(metrics, "output_tokens_per_second", "successful", "mean")
	config := data{"profile": data{"kind": s.Profile}, "strategy": data{"max_concurrency": workers}}
	return data{"metadata": data{"runner": "logos-frozen-replay"}, "benchmarks": []any{data{"start_time": float64(start.UnixNano()) / 1e9, "end_time": float64(end.UnixNano()) / 1e9, "metrics": metrics, "config": config}}}, nil
}
