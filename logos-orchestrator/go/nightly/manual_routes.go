package nightly

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"logos.local/orchestrator/identity"
)

func (a *API) manualRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /internal/model_benchmarks/jobs/{job}/v1/{operation...}", a.jobInference)
	for path, handler := range map[string]http.HandlerFunc{"/internal/model_benchmarks/run": a.startManual, "/internal/model_benchmarks/limits": a.manualLimits, "/internal/model_benchmarks/jobs/{job}/cancel": a.cancelManual} {
		m.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if code, msg := identity.InternalAccess(r, a.Secret, "Internal endpoint disabled"); code != 0 {
				fail(w, code, msg)
				return
			}
			handler(w, r)
		})
	}
}
func (a *API) startManual(w http.ResponseWriter, r *http.Request) {
	var raw data
	if !receive(w, r, &raw) {
		return
	}
	req, e := parseRunRequest(raw)
	if e != nil {
		fail(w, 422, e.Error())
		return
	}
	accepted, e := a.admitBenchmark(r.Context(), req, "", nil, nil)
	if e != nil {
		var f maintenanceError
		var b invalidInput
		switch {
		case errors.As(e, &f):
			fail(w, f.code, f.message)
		case errors.As(e, &b):
			fail(w, 400, b.Error())
		default:
			fail(w, 503, "Benchmark service unavailable")
		}
		return
	}
	reply(w, 202, data{"job_id": accepted.id, "status": "pending", "provider_id": accepted.provider, "provider_name": accepted.providerName, "model_provider_id": req.Pair, "model_name": accepted.model})
}
func (a *API) cancelManual(w http.ResponseWriter, r *http.Request) {
	id, e := strconv.ParseInt(r.PathValue("job"), 10, 64)
	if e != nil || id < 1 {
		fail(w, 422, "Invalid benchmark job")
		return
	}
	res, e := a.DB.ExecContext(r.Context(), `UPDATE jobs SET status='failed',error_message='Benchmark cancelled by administrator',updated_at=now() WHERE id=$1 AND environment='model-provider-benchmark' AND status IN('pending','running')`, id)
	if e != nil {
		fail(w, 503, "Benchmark database unavailable")
		return
	}
	n, e := res.RowsAffected()
	if e != nil || n < 1 {
		fail(w, 404, "Active benchmark job not found")
		return
	}
	a.mu.Lock()
	if j := a.jobs[id]; j != nil {
		j.cancel()
	}
	a.mu.Unlock()
	reply(w, 200, data{"job_id": id, "status": "failed"})
}

// Shutdown closes admission, cancels running measurements and waits until their
// process groups have exited and their worker reservations have been released.
func (a *API) Shutdown(ctx context.Context) error {
	a.mu.Lock()
	a.stopping = true
	pending := make([]<-chan struct{}, 0, len(a.jobs))
	for _, j := range a.jobs {
		j.cancel()
		pending = append(pending, j.done)
	}
	a.mu.Unlock()
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
