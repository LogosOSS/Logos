package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"logos.local/worker/device"
)

type laneObservation struct {
	at       time.Time
	models   []map[string]any
	metrics  map[string]any
	usage    device.ProcessUsage
	counters map[string]float64
}

type laneEndpoint struct {
	lane       *managedLane
	id, model  string
	port, pid  int
	sleep      bool
	ready      bool
	generation uint64
}

func (e *laneEngine) endpoints() []laneEndpoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	var result []laneEndpoint
	for _, id := range e.order {
		l := e.lanes[id]
		if l == nil || l.exitCode != nil || l.process == nil {
			continue
		}
		result = append(result, laneEndpoint{
			lane: l, id: id, model: l.config.Model, port: l.port, pid: l.process.Process.Pid,
			sleep: l.config.Engine.Sleep, ready: l.state == "loaded", generation: l.sleepGeneration,
		})
	}
	return result
}

var labelPattern = regexp.MustCompile(`([a-zA-Z_][a-zA-Z_0-9]*)="((?:[^"\\]|\\.)*)"`)

func metricSample(line string) (string, map[string]string, string, bool) {
	i := strings.IndexAny(line, "{ \t")
	if i <= 0 {
		return "", nil, "", false
	}
	name := line[:i]
	rest := line[i:]
	labels := map[string]string{}
	if rest[0] == '{' {
		// A quoted label can contain braces and escaped quotes.
		quoted, escaped, end := false, false, -1
		for j := 1; j < len(rest); j++ {
			c := rest[j]
			if escaped {
				escaped = false
				continue
			}
			if quoted && c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				quoted = !quoted
				continue
			}
			if !quoted && c == '}' {
				end = j
				break
			}
		}
		if end < 0 {
			return "", nil, "", false
		}
		for _, m := range labelPattern.FindAllStringSubmatch(rest[1:end], -1) {
			v, err := strconv.Unquote(`"` + m[2] + `"`)
			if err != nil {
				return "", nil, "", false
			}
			labels[m[1]] = v
		}
		rest = rest[end+1:]
	}
	value := strings.Fields(rest)
	if len(value) == 0 {
		return "", nil, "", false
	}
	return name, labels, strings.Join(value, " "), true
}

func vllmMetrics(raw string) (map[string]any, map[string]float64) {
	result := map[string]any{"engine": "vllm"}
	for _, name := range []string{"queue_waiting", "requests_running", "gpu_cache_usage_percent", "prefix_cache_hit_rate", "mtp_acceptance_rate", "mtp_acceptance_rate_per_position", "mtp_draft_tokens_total", "mtp_accepted_tokens_total", "prompt_tokens_total", "generation_tokens_total", "last_prefill_s", "last_prefill_tokens"} {
		result[name] = nil
	}
	hist := map[string]string{"time_to_first_token_seconds": "ttft_histogram", "time_per_output_token_seconds": "tpot_histogram", "e2e_request_latency_seconds": "e2e_latency_histogram"}
	for _, k := range hist {
		result[k] = map[string]float64{}
	}
	counts := map[string]float64{}
	var positions []float64
	for line := range strings.SplitSeq(raw, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		name, labels, s, ok := metricSample(line)
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(strings.Fields(s)[0], 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		name = strings.TrimPrefix(name, "vllm:")
		if name == "cache_config_info" {
			dtype := labels["cache_dtype"]
			if value == 1 && dtype != "auto" && slices.Contains(cacheTypes, dtype) {
				result["resolved_kv_cache_dtype"] = dtype
			}
			continue
		}
		for metric, field := range hist {
			switch name {
			case metric + "_bucket":
				result[field].(map[string]float64)[labels["le"]] = value
			case metric + "_sum", metric + "_count":
				counts[name] = value
			}
		}
		key := strings.TrimSuffix(name, "_total")
		switch key {
		case "num_requests_waiting":
			result["queue_waiting"] = value
		case "num_requests_running":
			result["requests_running"] = value
		case "gpu_cache_usage_perc", "gpu_cache_usage_percent", "kv_cache_usage_perc", "kv_cache_usage_percent":
			result["gpu_cache_usage_percent"] = value * 100
		case "prefix_cache_hit_rate":
			result["prefix_cache_hit_rate"] = value
		case "prefix_cache_queries", "gpu_prefix_cache_queries":
			counts["queries"] += value
		case "prefix_cache_hits", "gpu_prefix_cache_hits":
			counts["hits"] += value
		case "spec_decode_num_drafts":
			counts["drafts"] += value
		case "spec_decode_num_accepted_tokens_per_pos":
			// Bound the allocation even if a scrape contains a corrupt position label.
			if pos, err := strconv.ParseUint(labels["position"], 10, 16); err == nil {
				if size := int(pos) + 1 - len(positions); size > 0 {
					positions = append(positions, make([]float64, size)...)
				}
				positions[pos] += value
			}
		case "spec_decode_num_draft_tokens":
			counts["draft"] += value
		case "spec_decode_num_accepted_tokens":
			counts["accepted"] += value
		case "prompt_tokens", "generation_tokens":
			result[key+"_total"] = value
			counts[key] = value
		}
	}
	if result["prefix_cache_hit_rate"] == nil && counts["queries"] > 0 {
		result["prefix_cache_hit_rate"] = counts["hits"] / counts["queries"]
	}
	if counts["draft"] > 0 || counts["accepted"] > 0 {
		result["mtp_draft_tokens_total"] = counts["draft"]
		result["mtp_accepted_tokens_total"] = counts["accepted"]
		if counts["draft"] > 0 {
			result["mtp_acceptance_rate"] = counts["accepted"] / counts["draft"]
		}
	}
	if counts["drafts"] > 0 && len(positions) > 0 {
		for i := range positions {
			positions[i] /= counts["drafts"]
		}
		result["mtp_acceptance_rate_per_position"] = positions
	}
	return result, counts
}

type laneRefresh struct {
	revision uint64
	done     chan struct{}
}

// Each in-flight observation belongs to one lifecycle revision. A transition,
// replacement or new command after completion always obtains a new sample.
func (e *laneEngine) refreshLanes(ctx context.Context) {
	e.mu.Lock()
	if len(e.lanes) == 0 {
		e.mu.Unlock()
		return
	}
	reading := e.observing
	if reading == nil || reading.revision != e.revision {
		reading = &laneRefresh{e.revision, make(chan struct{})}
		e.observing = reading
		go func(r *laneRefresh) {
			probe, stop := context.WithTimeout(context.WithoutCancel(ctx), 12*time.Second)
			defer stop()
			e.observeLanes(probe)
			e.mu.Lock()
			if e.observing == r {
				e.observing = nil
			}
			close(r.done)
			e.mu.Unlock()
		}(reading)
	}
	e.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-reading.done:
	}
}

func (e *laneEngine) observeLanes(ctx context.Context) {
	endpoints := e.endpoints()
	if len(endpoints) == 0 {
		return
	}
	var wg sync.WaitGroup
	procDone := make(chan struct{})
	var processes []device.ComputeProcess
	wg.Go(func() { defer close(procDone); processes, _ = device.ComputeProcesses(ctx) })
	for _, ep := range endpoints {
		wg.Go(func() {
			obs := laneObservation{at: time.Now(), models: []map[string]any{}}
			var probes sync.WaitGroup
			probes.Go(func() {
				raw, _ := localGet(ctx, ep.port, http.MethodGet, "/v1/models", 10*time.Second)
				var body struct{ Data []struct{ ID string } }
				if json.Unmarshal(raw, &body) == nil {
					for _, m := range body.Data {
						obs.models = append(obs.models, map[string]any{"name": m.ID, "size": 0, "size_vram": 0, "expires_at": nil, "digest": nil, "details": map[string]string{"backend": "vllm"}})
					}
				}
			})
			probes.Go(func() {
				raw, _ := localGet(ctx, ep.port, http.MethodGet, "/metrics", 5*time.Second)
				obs.metrics, obs.counters = vllmMetrics(string(raw))
			})
			var sleepProbe error
			var sleeping *bool
			if ep.ready && ep.sleep {
				probes.Go(func() {
					sleeping, sleepProbe = probeSleep(ctx, ep.port)
				})
			}
			probes.Wait()
			<-procDone
			obs.usage = device.ProcessMemory(ep.pid, processes)
			e.applyLaneObservation(ep, obs, sleepProbe, sleeping)
		})
	}
	wg.Wait()
}

// A valid response establishes liveness. Only a boolean or numeric state
// can change the last confirmed admission decision.
func probeSleep(ctx context.Context, port int) (*bool, error) {
	raw, err := localGet(ctx, port, http.MethodGet, "/is_sleeping", 5*time.Second)
	if err != nil {
		return nil, err
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	switch value := object(payload)["is_sleeping"].(type) {
	case bool:
		return &value, nil
	case float64:
		sleeping := value != 0
		return &sleeping, nil
	default:
		return nil, nil
	}
}

func (e *laneEngine) applyLaneObservation(ep laneEndpoint, obs laneObservation, sleepProbe error, sleeping *bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := ep.lane
	if e.lanes[ep.id] != l || l.exitCode != nil || obs.at.Before(l.observation.at) {
		return
	}
	// A probe spanning a sleep or wake would charge the old VRAM usage to
	// the new state and bias subsequent placement decisions.
	if ep.generation != l.sleepGeneration || l.transition == "falling_asleep" || l.transition == "waking" {
		return
	}
	prev := l.observation.counters
	delta := func(k string) float64 { return obs.counters[k] - prev[k] }
	dt, dp := delta("time_to_first_token_seconds_count"), delta("time_per_output_token_seconds_count")
	if dt > 0 && dp > 0 {
		if s := delta("time_to_first_token_seconds_sum")/dt - delta("time_per_output_token_seconds_sum")/dp; s > 0 {
			obs.metrics["last_prefill_s"] = s
		}
		if tokens := delta("prompt_tokens") / dt; tokens > 0 {
			obs.metrics["last_prefill_tokens"] = tokens
		}
	}
	// Startup can spend minutes compiling before the HTTP server listens.
	// Keep memory accounting, but only judge probes begun after readiness.
	if ep.ready {
		e.recordLivenessLocked(l, obs, sleepProbe)
	}
	l.observation = obs
	if ep.ready && sleeping != nil && l.transition == "" {
		l.sleeping = "awake"
		if *sleeping {
			l.sleeping = "sleeping"
		}
	}
	e.recordProfileLocked(l)
}

func (e *laneEngine) BridgeMetrics(ctx context.Context) (string, error) {
	endpoints := e.endpoints()
	texts := make([]string, len(endpoints))
	e.mu.Lock()
	path, timeout := e.cfg.Engines.VLLM.MetricsPath, time.Duration(e.cfg.Engines.VLLM.MetricsTimeout)*time.Second
	e.mu.Unlock()
	var wg sync.WaitGroup
	for i, ep := range endpoints {
		wg.Go(func() { b, _ := localGet(ctx, ep.port, http.MethodGet, path, timeout); texts[i] = string(b) })
	}
	wg.Wait()
	seen := map[string]bool{}
	var w strings.Builder
	for i, body := range texts {
		for line := range strings.SplitSeq(body, "\n") {
			if strings.HasPrefix(line, "#") {
				f := strings.Fields(line)
				if len(f) >= 3 && (f[1] == "HELP" || f[1] == "TYPE") {
					key := f[1] + " " + f[2]
					if !seen[key] {
						seen[key] = true
						w.WriteString(line + "\n")
					}
				}
				continue
			}
			name, labels, value, ok := metricSample(line)
			if !ok {
				continue
			}
			labels["lane_id"] = endpoints[i].id
			labels["model"] = endpoints[i].model
			var pairs []string
			for k, v := range labels {
				pairs = append(pairs, k+"="+strconv.Quote(v))
			}
			slices.Sort(pairs)
			w.WriteString(name + "{" + strings.Join(pairs, ",") + "} " + value + "\n")
		}
	}
	return w.String(), ctx.Err()
}
