package nightly

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"logos.local/orchestrator/worker"
)

var benchmarkClient = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 32, MaxIdleConns: 64, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func safeObject(raw any) data {
	out, _ := worker.RedactServing(raw).(map[string]any)
	if out == nil {
		return data{}
	}
	return out
}

func runURL(job int64, t benchmarkTarget) (string, error) {
	internal := strings.TrimRight(setting("LOGOS_BENCHMARK_INTERNAL_BASE_URL", "http://127.0.0.1:8080"), "/")
	if t.Kind == "logosnode" {
		if _, ok := secureTarget(internal); !ok {
			return "", errors.New("Internal benchmark credentials require HTTPS or a loopback HTTP URL")
		}
		return fmt.Sprintf("%s/internal/model_benchmarks/jobs/%d", internal, job), nil
	}
	norm := strings.TrimRight(t.Endpoint, "/")
	u, e := url.Parse(norm)
	if e != nil {
		return "", e
	}
	domain := strings.TrimSpace(os.Getenv("LOGOS_DOMAIN"))
	if domain != "" {
		if !strings.Contains(domain, "://") {
			domain = "//" + domain
		}
		own, _ := url.Parse(domain)
		if own != nil && strings.EqualFold(own.Hostname(), u.Hostname()) {
			if _, ok := secureTarget(internal); !ok {
				return "", errors.New("Internal benchmark credentials require HTTPS or a loopback HTTP URL")
			}
			return internal + strings.TrimRight(u.EscapedPath(), "/"), nil
		}
	}
	return norm, nil
}
func apiOperation(base, op string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/v1") {
		return base + "/" + op
	}
	return base + "/v1/" + op
}
func warmup(ctx context.Context, base, model string, headers http.Header) error {
	ctx, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	raw, _ := json.Marshal(data{"model": model, "messages": []data{{"role": "user", "content": "Reply with OK."}}, "max_tokens": 1, "stream": false})
	r, e := http.NewRequestWithContext(ctx, "POST", apiOperation(base, "chat/completions"), bytes.NewReader(raw))
	if e != nil {
		return e
	}
	r.Header = headers.Clone()
	r.Header.Set(phaseHeader, "warmup")
	r.Header.Set("Content-Type", "application/json")
	resp, e := benchmarkClient.Do(r)
	if e != nil {
		return errors.New("Benchmark warm-up transport failed")
	}
	defer resp.Body.Close()
	n, readErr := io.Copy(io.Discard, io.LimitReader(resp.Body, (1<<20)+1))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Benchmark warm-up failed with HTTP %d", resp.StatusCode)
	}
	if readErr != nil || n > 1<<20 {
		return errors.New("Benchmark warm-up returned an incomplete or oversized response")
	}
	return nil
}
func scenario(base string, t benchmarkTarget, h http.Header, s runSettings, file string) data {
	extras := data{"body": data{"max_tokens": s.MaxOutput}}
	backend := data{"kind": "openai_http", "verify": true, "follow_redirects": false, "target": base, "model": t.Name, "request_format": "/v1/chat/completions", "extras": extras}
	if t.Kind == "logosnode" {
		headers := map[string]string{}
		for k := range h {
			headers[strings.ToLower(k)] = h.Get(k)
		}
		backend["validate_backend"] = false
		extras["headers"] = headers
	} else if t.Credential != "" {
		backend["api_key"] = t.Credential
	}
	profile := data{"kind": s.Profile}
	if s.Profile == "concurrent" {
		profile["streams"] = s.Concurrency
	}
	spec := data{"backend": backend, "profile": profile, "constraints": []data{{"kind": "max_requests", "count": s.Samples}, {"kind": "max_errors", "count": 1}}, "data": []data{{"kind": "huggingface", "source": s.Dataset, "load_kwargs": data{"name": s.Subset, "split": s.Split}}}, "data_column_mapper": data{"kind": "generative_column_mapper", "column_mappings": data{"text_column": s.TextColumn}}, "data_loader": data{"kind": "pytorch", "samples": s.Samples, "shuffle": false}, "seed": data{"kind": "static", "value": s.Seed}, "metrics": data{"kind": "generative", "sample_size": 0}, "outputs": []data{{"kind": "json", "path": file}}}
	return data{"metadata": data{"labels": data{"dataset": s.Dataset, "purpose": "logos-model-provider-performance"}}, "spec": spec}
}

func guidellmReport(ctx context.Context, base string, t benchmarkTarget, h http.Header, s runSettings) (data, error) {
	program, e := exec.LookPath("guidellm")
	if e != nil {
		return nil, errors.New("GuideLLM executable is not installed in the orchestrator")
	}
	dir, e := os.MkdirTemp("", "logos-guidellm-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(dir)
	report, file := filepath.Join(dir, "benchmarks.json"), filepath.Join(dir, "scenario.json")
	raw, e := json.Marshal(scenario(base, t, h, s, report))
	if e != nil {
		return nil, e
	}
	if e = os.WriteFile(file, raw, 0600); e != nil {
		return nil, e
	}
	run, stop := context.WithTimeout(ctx, 2*time.Hour)
	defer stop()
	cmd := exec.CommandContext(run, program, "run", "--config", file)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		e := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(e, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return e
	}
	cmd.WaitDelay = 5 * time.Second
	if e = cmd.Run(); e != nil {
		if run.Err() != nil {
			return nil, run.Err()
		}
		return nil, fmt.Errorf("GuideLLM exited unsuccessfully: %v", e)
	} // The child output can contain prompts or credentials.
	f, e := os.Open(report)
	if e != nil {
		return nil, errors.New("GuideLLM did not create a benchmark report")
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Size() > 64<<20 {
		return nil, errors.New("GuideLLM produced an invalid report")
	}
	var out data
	d := json.NewDecoder(f)
	d.UseNumber()
	if e = d.Decode(&out); e != nil {
		return nil, errors.New("GuideLLM produced an invalid report")
	}
	return out, nil
}

func (a *API) setStage(ctx context.Context, id int64, stage string, progress data, samples int) error {
	fields := maps.Clone(progress)
	if fields == nil {
		fields = data{}
	}
	fields["stage"], fields["total_samples"], fields["started_samples"] = stage, samples, 0
	a.mu.Lock()
	if j := a.jobs[id]; j != nil {
		j.progress = nil
		if stage == "benchmarking" {
			index, _ := progress["run_index"].(int)
			j.progress = &sampleProgress{total: samples, last: time.Now(), index: index}
			fields["completed_samples"] = 0
		}
	}
	a.mu.Unlock()
	raw, e := json.Marshal(fields)
	if e != nil {
		return e
	}
	result, e := a.DB.ExecContext(ctx, `UPDATE jobs SET status='running',result_payload=$2::jsonb,updated_at=now() WHERE id=$1 AND environment='model-provider-benchmark' AND status IN('pending','running') AND coalesce(request_payload->>'recovery_fenced','false')!='true'`, id, string(raw))
	if e != nil {
		return e
	}
	n, e := result.RowsAffected()
	if e == nil && n == 0 {
		return errors.New("Benchmark cancelled or lease expired")
	}
	return e
}

func (a *API) executeBenchmark(id int64, req runRequest, j *manualJob) {
	defer func() {
		j.cancel()
		if j.hold != nil {
			j.hold.Release()
		}
		ctx, stop := context.WithTimeout(context.WithoutCancel(j.ctx), 5*time.Second)
		defer stop()
		_, _ = a.DB.ExecContext(ctx, "DELETE FROM maintenance_benchmark WHERE job_id=$1", id)
		a.mu.Lock()
		delete(a.jobs, id)
		close(j.done)
		a.mu.Unlock()
	}()
	ctx, stop := context.WithCancel(j.ctx)
	defer stop()
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			res, e := a.DB.ExecContext(check, `UPDATE jobs SET updated_at=now() WHERE id=$1 AND environment='model-provider-benchmark' AND status IN('pending','running') AND coalesce(request_payload->>'recovery_fenced','false')!='true'`, id)
			cancel()
			if e != nil || j.hold != nil && !j.hold.Current() {
				stop()
				return
			}
			n, e := res.RowsAffected()
			if e != nil || n < 1 {
				stop()
				return
			}
		}
	}()
	defer func() { stop(); <-renewDone }()
	configs, reps := req.configs()
	index := 0
	base, e := runURL(id, j.target)
	headers := make(http.Header)
	if j.hold != nil {
		headers = affinityHeaders(a.Secret, id, j.target.Provider, j.target.Name)
	} else if j.target.Credential != "" {
		headers.Set("Authorization", "Bearer "+j.target.Credential)
	}
	var progress data
	var current runSettings
	for ci, s := range configs {
		if e != nil {
			break
		}
		for rep := 1; rep <= reps; rep++ {
			current = s
			index++
			if req.Batch != nil {
				progress = data{"run_index": index, "total_runs": len(configs) * reps, "completed_runs": index - 1, "configuration_index": ci + 1, "repetition": rep}
			}
			e = a.runMeasurement(ctx, id, j, current, base, headers, progress, index == len(configs)*reps)
			if e != nil {
				break
			}
		}
	}
	if e != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		message := e.Error()
		if j.target.Credential != "" {
			message = strings.ReplaceAll(message, j.target.Credential, "[redacted]")
		}
		if len(message) > 1000 {
			message = string([]rune(message)[:min(1000, len([]rune(message)))])
		}
		out := maps.Clone(progress)
		if out == nil {
			out = data{}
		}
		details, _ := json.Marshal(current)
		var settings data
		_ = decode(details, &settings)
		backend := str(current.Overrides["attention_backend"])
		if backend == "" {
			backend = "Worker automatic selection"
		}
		out["stage"] = "failed"
		out["failure"] = benchmarkFailure(j.target.Name, backend, settings, message, e)
		raw, _ := json.Marshal(out)
		_, _ = a.DB.ExecContext(cleanup, `UPDATE jobs SET status='failed',error_message=$2,result_payload=$3::jsonb,updated_at=now() WHERE id=$1 AND environment='model-provider-benchmark' AND status IN('pending','running')`, id, message, string(raw))
	}
}
func benchmarkFailure(model, backend string, settings data, message string, cause error) data {
	failure := data{"model": model, "attention_backend": backend, "settings": safeObject(settings), "details": message}
	var denial refused
	if errors.As(cause, &denial) && denial.reason == "nightly_gpu_budget" {
		failure["reason_code"] = denial.reason
	}
	return failure
}

func (a *API) runMeasurement(ctx context.Context, id int64, j *manualJob, s runSettings, base string, h http.Header, progress data, final bool) error {
	if e := a.setStage(ctx, id, "preparing_worker", progress, s.Samples); e != nil {
		return e
	}
	serving := data{}
	if j.hold != nil {
		if e := a.prepareBenchmark(ctx, j, s, func(stage string) error { return a.setStage(ctx, id, stage, progress, s.Samples) }); e != nil {
			return e
		}
	}
	if e := a.setStage(ctx, id, "warming_up", progress, s.Samples); e != nil {
		return e
	}
	if e := warmup(ctx, base, j.target.Name, h); e != nil {
		return e
	}
	if e := a.setStage(ctx, id, "benchmarking", progress, s.Samples); e != nil {
		return e
	}
	var report data
	var err error
	var work snapshot
	dataset := s.Dataset
	if s.Workload == nil {
		report, err = guidellmReport(ctx, base, j.target, h, s)
	} else {
		var rows []data
		work, rows, err = a.loadSnapshot(ctx, *s.Workload, j.target.Model)
		if err == nil {
			if work.Name == "" || work.ModelName != j.target.Name || work.Count != s.Samples {
				return bad("Snapshot model and request count must match the benchmark")
			}
			report, err = frozenReport(ctx, base, j.target.Name, h, s, rows, work.coding)
		}
		dataset = "requests/" + *s.Workload
	}
	if err != nil {
		return err
	}
	if j.hold != nil {
		if !j.hold.Current() {
			return worker.ErrBenchmarkOwner
		}
		snap, e := a.Registry.Snapshot(j.target.Provider)
		if e != nil {
			return e
		}
		lane, e := servingLane(runtimeData(snap), j.target.Name, j.hold.Lane())
		if e != nil {
			return e
		}
		serving = worker.PublicServingSettings(lane)
	}
	for _, raw := range arr(report["benchmarks"]) {
		b := obj(raw)
		metrics := obj(b["metrics"])
		total := obj(metrics["request_totals"])
		if numeric(total["successful"]) != float64(s.Samples) || numeric(total["total"]) != float64(s.Samples) || numeric(total["errored"]) != 0 || numeric(total["incomplete"]) != 0 {
			continue
		}
		when := func(k, fallback string) any {
			v := b[k]
			if v == nil {
				v = obj(b["scheduler_metrics"])[fallback]
			}
			if v == nil {
				return nil
			}
			return time.Unix(0, int64(numeric(v)*1e9)).UTC().Format(time.RFC3339Nano)
		}
		start, end := when("start_time", "measure_start_time"), when("end_time", "measure_end_time")
		config := data{"tool": "guidellm", "measurement": data{"started_at": start, "ended_at": end}, "metadata": safeObject(report["metadata"]), "scenario": safeObject(report["config"]), "benchmark": safeObject(b["config"]), "serving": serving, "requested_overrides": safeObject(s.Overrides)}
		if s.Workload != nil {
			m := data{"id": work.ID, "name": work.Name, "provenance": work.Provenance, "request_count": work.Count}
			if work.Created != "" {
				m["created_at"] = work.Created
			}
			if len(work.coding) > 0 {
				m["coding_checks"] = work.coding
			}
			config["workload"] = m
			config["tool"] = "logos-frozen-replay-v1"
		}
		result := benchmarkResult{job: id, samples: s.Samples, dataset: dataset, end: end, configuration: config, metrics: metrics}
		return a.persistMeasurement(ctx, j, result, progress, final)
	}
	return fmt.Errorf("GuideLLM did not complete all %d requests successfully", s.Samples)
}

type benchmarkResult struct {
	job                    int64
	samples                int
	dataset                string
	end                    any
	configuration, metrics data
}

func (a *API) persistMeasurement(ctx context.Context, j *manualJob, result benchmarkResult, progress data, final bool) error {
	id := result.job
	c, e := json.Marshal(result.configuration)
	if e != nil {
		return e
	}
	m, e := json.Marshal(result.metrics)
	if e != nil {
		return e
	}
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var valid int
	e = tx.QueryRowContext(ctx, `SELECT 1 FROM jobs WHERE id=$1 AND environment='model-provider-benchmark' AND status='running' AND coalesce(request_payload->>'recovery_fenced','false')!='true' FOR UPDATE`, id).Scan(&valid)
	if errors.Is(e, sql.ErrNoRows) {
		return errors.New("Benchmark cancelled or lease expired")
	}
	if e != nil {
		return e
	}
	out := maps.Clone(progress)
	if out == nil {
		out = data{}
	} else {
		out["completed_runs"] = out["run_index"]
	}
	status, stage := "running", "between_runs"
	if final {
		status, stage = "success", "completed"
	}
	out["stage"] = stage
	var capture measurement
	if j.recheck != nil {
		// Diagnostics belong to the original trial and never enter the ranking.
		capture.ID, capture.SampleSize = id, result.samples
		if e = decode(c, &capture.Configuration); e != nil {
			return e
		}
		if e = decode(m, &capture.Metrics); e != nil {
			return e
		}
	} else {
		var measurementID int64
		e = tx.QueryRowContext(ctx, `INSERT INTO model_provider_benchmarks(model_provider_id,configuration,dataset,sample_size,metrics,recorded_at) VALUES($1,$2::jsonb,$3,$4,$5::jsonb,coalesce($6::timestamptz,now())) RETURNING id`, j.target.Pair, string(c), result.dataset, result.samples, string(m), result.end).Scan(&measurementID)
		if e != nil {
			return e
		}
		out["benchmark_id"] = measurementID
	}
	raw, e := json.Marshal(out)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, "UPDATE jobs SET status=$2,result_payload=$3::jsonb,error_message=NULL,updated_at=now() WHERE id=$1", id, status, string(raw))
	if e != nil {
		return e
	}
	if e = tx.Commit(); e == nil && j.recheck != nil {
		j.recheck.result = capture
	}
	return e
}

func applied(want, got data) bool {
	if got == nil {
		return false
	}
	for k, v := range want {
		if !sameJSON(v, got[k]) {
			return false
		}
	}
	return true
}

func applyOverrides(current, changes data) data {
	out := data{}
	maps.Copy(out, current)
	extra := arr(current["extra_args"])
	for _, k := range []string{"pipeline_parallel_size", "max_num_batched_tokens", "hf_overrides"} {
		v, ok := changes[k]
		if !ok {
			continue
		}
		flag := "--" + strings.ReplaceAll(k, "_", "-")
		updated := make([]any, 0, len(extra)+2)
		for i := 0; i < len(extra); i++ {
			arg := str(extra[i])
			if arg == flag {
				i++
				continue
			}
			if !strings.HasPrefix(arg, flag+"=") {
				updated = append(updated, extra[i])
			}
		}
		raw, _ := json.Marshal(v)
		extra = append(updated, flag, string(raw))
	}
	if len(extra) > 0 || current["extra_args"] != nil {
		out["extra_args"] = extra
	}
	for k, v := range changes {
		if k != "pipeline_parallel_size" && k != "max_num_batched_tokens" && k != "hf_overrides" {
			out[k] = v
		}
	}
	return out
}

func (a *API) prepareBenchmark(ctx context.Context, j *manualJob, s runSettings, stage func(string) error) error {
	ctx, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	pid := j.target.Provider
	var locked bool
	e := a.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM lane_locks WHERE provider_id=$1 AND lane_id='*' AND locked)", pid).Scan(&locked)
	if e != nil {
		return e
	}
	if locked || a.Registry.IsCordoned(pid) {
		return errors.New("Worker is locked. Unlock it to run a benchmark there.")
	}
	if e := j.hold.WaitDrained(ctx); e != nil {
		return e
	}
	snap, e := a.Registry.Snapshot(pid)
	if e != nil {
		return e
	}
	lane, e := servingLane(runtimeData(snap), j.target.Name, j.hold.Lane())
	if e != nil {
		return e
	}
	recovering := len(s.Overrides) > 0 && (lane["runtime_state"] == "stopped" || lane["runtime_state"] == "error")
	ready := func() error {
		lease, e := a.Registry.AcquireWarm(j.hold.Context(ctx), []int64{pid}, j.target.Name, 0)
		if e == nil {
			lease.Release()
		}
		return e
	}
	if !recovering {
		if e = ready(); e != nil {
			return e
		}
	}
	if len(s.Overrides) == 0 {
		return nil
	}
	snap, e = a.Registry.Snapshot(pid)
	if e != nil {
		return e
	}
	rt := runtimeData(snap)
	lane, e = servingLane(rt, j.target.Name, j.hold.Lane())
	if e != nil {
		return e
	}
	limits, e := workerLimits(rt, j.target.Name, j.hold.Lane(), j.baseline)
	if e != nil {
		return e
	}
	if e = validateWorkerOverrides(s.Overrides, limits, j.hold.Lane() != ""); e != nil {
		return e
	}
	config := obj(lane["lane_config"])
	if config["vllm"] != true {
		return errors.New("Serving overrides require an existing vLLM lane on this worker")
	}
	current := obj(config["vllm_config"])
	start := current
	if j.baseline != nil {
		start = j.baseline
	}
	updated := applyOverrides(start, s.Overrides)
	if sameJSON(updated, current) && !recovering {
		return nil
	}
	laneID := str(lane["lane_id"])
	if laneID == "" {
		return errors.New("Benchmark lane disappeared before reconfiguration")
	}
	params := data{"lane_id": laneID, "updates": data{"vllm_config": updated}, "require_idle": true}
	if recovering {
		params["force_restart"] = true
	}
	if j.hold.Lane() != "" {
		params["nightly_gpu_budget"] = true
	}
	if e = stage("reconfiguring_worker"); e != nil {
		return e
	}
	frame, e := j.hold.BoundCommand(ctx, "reconfigure_lane", params)
	if e != nil {
		return e
	}
	if !frame.Success {
		if j.baseline != nil && frame.Reason == "nightly_gpu_budget" {
			return refused{frame.Reason, frame.Error}
		}
		return errors.New("Worker refused the requested vLLM configuration")
	}
	var result data
	if decode(frame.Result, &result) != nil || !applied(updated, obj(sub(result, "lane_config", "vllm_config"))) {
		return errors.New("Worker did not confirm the requested vLLM configuration")
	}
	if e = stage("waiting_for_model"); e != nil {
		return e
	}
	confirm, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		if !j.hold.Current() {
			return worker.ErrBenchmarkOwner
		}
		ss, e := a.Registry.Snapshot(pid)
		if e != nil {
			return e
		}
		observed, e := servingLane(runtimeData(ss), j.target.Name, laneID)
		if e == nil && applied(updated, obj(sub(observed, "lane_config", "vllm_config"))) {
			return ready()
		}
		select {
		case <-confirm.Done():
			return errors.New("Worker did not publish the requested vLLM configuration")
		case <-time.After(time.Second):
		}
	}
}
