package nightly

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"logos.local/orchestrator/inference"
)

const jobHeader = "X-Logos-Benchmark-Job-Id"
const providerHeader = "X-Logos-Benchmark-Provider-Id"
const phaseHeader = "X-Logos-Benchmark-Phase"
const tokenHeader = "X-Logos-Benchmark-Token"

func affinityToken(secret string, job, provider int64, model string) string {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d:%d:%s", job, provider, model)
	return hex.EncodeToString(m.Sum(nil))
}
func affinityHeaders(secret string, job, provider int64, model string) http.Header {
	h := make(http.Header)
	h.Set(jobHeader, strconv.FormatInt(job, 10))
	h.Set(providerHeader, strconv.FormatInt(provider, 10))
	h.Set(tokenHeader, affinityToken(secret, job, provider, model))
	h.Set(phaseHeader, "measurement")
	return h
}
func signedProvider(secret string, r *http.Request, job int64, model string) (int64, bool) {
	p, e := strconv.ParseInt(r.Header.Get(providerHeader), 10, 64)
	phase := r.Header.Get(phaseHeader)
	if e != nil || p <= 0 || job <= 0 || secret == "" || r.Header.Get(jobHeader) != strconv.FormatInt(job, 10) || phase != "" && phase != "warmup" && phase != "measurement" {
		return 0, false
	}
	return p, hmac.Equal([]byte(r.Header.Get(tokenHeader)), []byte(affinityToken(secret, job, p, model)))
}

func (a *API) jobInference(w http.ResponseWriter, r *http.Request) {
	operation := "v1/" + strings.Trim(r.PathValue("operation"), "/")
	if operation != "v1/chat/completions" && operation != "v1/messages" {
		fail(w, 404, "Unsupported benchmark operation")
		return
	}
	id, e := strconv.ParseInt(r.PathValue("job"), 10, 64)
	if e != nil || id < 1 {
		fail(w, 401, "Invalid benchmark worker affinity")
		return
	}
	raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 5_000_000))
	var body data
	if e != nil || json.Unmarshal(raw, &body) != nil || body == nil {
		fail(w, 400, "Invalid JSON body")
		return
	}
	model := strings.TrimSpace(str(body["model"]))
	provider, ok := signedProvider(a.Secret, r, id, model)
	if !ok {
		fail(w, 401, "Invalid benchmark worker affinity")
		return
	}
	a.manualState.mu.Lock()
	job := a.manualState.jobs[id]
	a.manualState.mu.Unlock()
	if job == nil || job.hold == nil || !job.hold.Current() {
		fail(w, 409, "Benchmark job is no longer running")
		return
	}
	if job.target.Provider != provider || job.target.Name != model {
		fail(w, 401, "Invalid benchmark worker affinity")
		return
	}
	if a.Inference == nil {
		fail(w, 503, "Benchmark lane preparation is unavailable")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(job.ctx, cancel)
	defer stop()
	// A fenced or already-cancelled durable job must not open another stream.
	// Only measurement requests advance the visible sample count.
	var active bool
	if r.Header.Get(phaseHeader) == "warmup" {
		e = a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM jobs WHERE id=$1 AND environment='model-provider-benchmark' AND status='running' AND coalesce(request_payload->>'recovery_fenced','false')!='true')`, id).Scan(&active)
	} else {
		res, err := a.DB.ExecContext(ctx, `UPDATE jobs SET result_payload=jsonb_set(coalesce(result_payload,'{}'::jsonb),'{started_samples}',to_jsonb(least(coalesce((result_payload->>'started_samples')::integer,0)+1,coalesce((result_payload->>'total_samples')::integer,0))),true),updated_at=now() WHERE id=$1 AND environment='model-provider-benchmark' AND status='running' AND coalesce(request_payload->>'recovery_fenced','false')!='true'`, id)
		e = err
		if err == nil {
			var n int64
			n, e = res.RowsAffected()
			active = n == 1
		}
	}
	if e != nil {
		if !errors.Is(e, context.Canceled) {
			fail(w, 503, "Benchmark database unavailable")
		}
		return
	}
	if !active {
		fail(w, 409, "Benchmark job is no longer running")
		return
	}
	r = r.WithContext(ctx)
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if r.Header.Get(phaseHeader) == "measurement" {
		w = a.observeMeasurement(w, id, job)
	}
	a.Inference.ServeBenchmark(w, r, operation, inference.BenchmarkTarget{Job: id, Model: job.target.Model, Provider: provider, Name: model, ProviderName: job.target.ProviderName, Reservation: job.hold})
}
