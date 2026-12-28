package nightly

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func comparedLatency(p data) string {
	var parts []string
	for _, v := range []struct{ k, label string }{{"median_latency_ms", "Median"}, {"p95_latency_ms", "p95"}} {
		b, bok := number(p["baseline_"+v.k])
		a, aok := number(p[v.k])
		if bok && aok {
			parts = append(parts, fmt.Sprintf("%s %.6g → %.6g ms", v.label, b, a))
		}
	}
	return strings.Join(parts, ", ")
}
func notificationText(p data) (string, string) {
	status, name := str(p["status"]), str(p["provider_name"])
	b, id := int64(numeric(p["baseline_id"])), int64(numeric(p["benchmark_id"]))
	if status == "adoption_failed" {
		cfg := obj(p["parameters"])
		var values []string
		for _, f := range []struct{ k, label string }{{"max_num_seqs", "Max sequences"}, {"max_num_batched_tokens", "Max batched tokens"}, {"kv_cache_dtype", "KV cache dtype"}, {"enable_prefix_caching", "Prefix caching"}, {"speculative_config", "Speculative decoding"}} {
			v, ok := cfg[f.k]
			if !ok {
				continue
			}
			label := fmt.Sprint(v)
			if f.k == "enable_prefix_caching" {
				label = "off"
				if v == true {
					label = "on"
				}
			}
			if f.k == "speculative_config" {
				label = fmt.Sprint(trialValue(f.k, v))
			}
			values = append(values, f.label+" "+label)
		}
		metric := comparedLatency(p)
		if metric == "" {
			metric = "Latency unavailable"
		}
		metric += fmt.Sprintf(" (baseline #%d → result).", b)
		if p["selection_policy"] != selectionPolicy && numeric(p["baseline_throughput"]) > 0 {
			n := numeric(p["throughput"])
			metric = fmt.Sprintf("Measured %.1f tok/s (%+.1f%% vs. baseline #%d).", n, (n/numeric(p["baseline_throughput"])-1)*100, b)
		}
		return "Nightly configuration adoption failed", strings.Join([]string{fmt.Sprintf("%s · Benchmark #%d · %s", name, id, strings.Join(values, " · ")), metric, "Could not apply the improved configuration. " + strings.TrimRight(str(p["reason"]), ".") + ".", "Check the nightly report for the status of the rollback."}, "\n")
	}
	title := "Nightly benchmark finished"
	if status == "capacity_deferred" {
		title = "Nightly benchmark deferred"
	} else if strings.HasPrefix(status, "interrupted") {
		title = "Nightly benchmark interrupted"
	}
	descriptions := map[string]string{"interrupted_recovered": "Benchmark interrupted; worker configuration recovered", "interrupted_recovery": "Benchmark interrupted; worker recovery in progress", "recovery_required": "Benchmark interrupted; worker recovery requires attention", "interrupted": "Benchmark interrupted", "completed": "Benchmark completed", "capacity_deferred": "Benchmark deferred pending GPU capacity"}
	reason := descriptions[status]
	if reason == "" && status != "" {
		reason = strings.ToUpper(status[:1]) + strings.ReplaceAll(status[1:], "_", " ")
	}
	lines := []string{fmt.Sprintf("%s · %v successful configurations", name, p["successful_configurations"]), reason + "."}
	if r := str(p["interruption_reason"]); r != "" {
		lines = append(lines, "Last interruption: "+strings.TrimRight(r, ".")+".")
	}
	if n := int(numeric(p["recovery_resumes"])); n > 0 {
		lines = append(lines, fmt.Sprintf("Retry rounds scheduled after recovery: %d.", n))
	}
	if p["recovery_retry_limit_reached"] == true {
		lines = append(lines, "The nightly retry limit was reached.")
	}
	if a := obj(p["production_adoption"]); a != nil {
		lines = append(lines, fmt.Sprintf("Worker confirmed configuration from benchmark #%v on the running lane.", a["benchmark_id"]))
	} else {
		lines = append(lines, "Production settings restored.")
	}
	if id > 0 {
		summary := fmt.Sprintf("Benchmark #%d.", id)
		if p["selection_policy"] == selectionPolicy {
			if l := comparedLatency(p); l != "" {
				summary += " " + l + " (baseline → result)."
			}
		} else if before, after := numeric(p["baseline_throughput"]), numeric(p["throughput"]); before > 0 && after > 0 {
			summary += fmt.Sprintf(" %.1f tok/s (%+.1f%% vs. the same-round baseline of %.1f tok/s).", after, (after/before-1)*100, before)
		}
		var changes []string
		for _, v := range arr(p["changes"]) {
			c := obj(v)
			key := str(c["parameter"])
			earlier, later := fmt.Sprint(c["before"]), fmt.Sprint(c["after"])
			if c["before"] == nil {
				earlier = "auto"
			}
			if key == "enable_prefix_caching" {
				label := func(x any) string {
					b, ok := x.(bool)
					if !ok {
						return "Not reported"
					}
					if b {
						return "Enabled"
					}
					return "Disabled"
				}
				key, earlier, later = "Prefix caching", label(c["before"]), label(c["after"])
			} else if key == "speculative_config" {
				earlier, later = fmt.Sprint(trialValue(key, c["before"])), fmt.Sprint(trialValue(key, c["after"]))
				key = "Speculative decoding"
			}
			changes = append(changes, key+": "+earlier+" → "+later)
		}
		if len(changes) > 0 {
			summary += " " + strings.Join(changes, " · ") + "."
		} else {
			summary += " No parameter changes."
		}
		lines = append(lines, summary)
	}
	return title, strings.Join(lines, "\n")
}
func (a *API) deliver(ctx context.Context) error {
	u, e := url.Parse(strings.TrimRight(os.Getenv("LOGOS_WEBSERVICE_URL"), "/"))
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "https" || a.Secret == "" {
		return nil
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/internal/notifications"
	rows, e := a.DB.QueryContext(ctx, "SELECT event_id,payload FROM benchmark_completion_events WHERE delivered_at IS NULL ORDER BY created_at LIMIT 20")
	if e != nil {
		return e
	}
	var events []struct {
		key string
		p   data
	}
	for rows.Next() {
		var key string
		var raw []byte
		if e = rows.Scan(&key, &raw); e != nil {
			rows.Close()
			return e
		}
		var p data
		if e = decode(raw, &p); e != nil {
			rows.Close()
			return e
		}
		events = append(events, struct {
			key string
			p   data
		}{key, p})
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, event := range events {
		title, msg := notificationText(event.p)
		raw, e := json.Marshal(data{"type": "benchmark_result_ready", "title": title, "body": msg, "payload": event.p, "targets": []data{{"kind": "role", "role": "logos_admin"}}, "actor_user_id": nil})
		if e != nil {
			return e
		}
		limited, cancel := context.WithTimeout(ctx, 10*time.Second)
		r, e := http.NewRequestWithContext(limited, "POST", u.String(), bytes.NewReader(raw))
		if e != nil {
			cancel()
			return e
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+a.Secret)
		r.Header.Set("Idempotency-Key", event.key)
		res, e := benchmarkClient.Do(r)
		if e != nil {
			cancel()
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		res.Body.Close()
		cancel()
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			if _, e = a.DB.ExecContext(ctx, "UPDATE benchmark_completion_events SET delivered_at=now() WHERE event_id=$1", event.key); e != nil {
				return e
			}
		}
	}
	return nil
}
