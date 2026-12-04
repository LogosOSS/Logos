package inference

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

type API struct {
	DB                                *sql.DB
	Auth                              *identity.Public
	Workers                           *worker.Registry
	ClientIP                          func(*http.Request) string
	Timeout, StreamIdle, QueueTimeout time.Duration
	quota                             localQuota
}

func (a *API) Routes(m *http.ServeMux) {
	for _, path := range []string{"chat/completions", "completions", "embeddings"} {
		for _, prefix := range []string{"/v1/", "/openai/"} {
			m.HandleFunc("POST "+prefix+path, func(w http.ResponseWriter, r *http.Request) { a.serve(w, r, "v1/"+path) })
		}
	}
}
func (a *API) serve(w http.ResponseWriter, r *http.Request, path string) {
	at := time.Now()
	if strings.Contains(r.URL.EscapedPath(), "%") {
		identity.PublicError(w, 404, "Not found")
		return
	}
	key, ok := a.Auth.Authenticate(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 50<<20))
	if err != nil {
		identity.PublicError(w, 413, "Request exceeds size limit")
		return
	}
	var p map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&p) != nil || p == nil || decoder.Decode(new(any)) != io.EOF {
		identity.PublicError(w, 400, "Invalid inference request")
		return
	}
	if _, multipart := p["_logos_multipart"]; multipart {
		identity.PublicError(w, 400, "Invalid multipart inference request")
		return
	}
	clientTimeout := requestTimeout(p["timeout_s"])
	store := ledger{a.DB}
	ip := ""
	if a.ClientIP != nil {
		ip = a.ClientIP(r)
	}
	rec, err := store.begin(r.Context(), key, r, raw, ip, at, clientTimeout)
	if err != nil {
		log.Printf("start inference ledger: %v", err)
		identity.PublicError(w, 503, "Usage database unavailable")
		return
	}
	outcome := tracking{full: rec.level == "FULL"}
	status, reason := "error", "Request interrupted"
	defer func() {
		now := time.Now()
		tokens := outcome.counts["total_tokens"]
		if tokens == 0 {
			tokens = outcome.counts["prompt_tokens"] + outcome.counts["completion_tokens"]
		}
		a.quota.record(key.ID, tokens, now)
		ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		defer stop()
		for i := 0; i < 3; i++ {
			if err := store.settle(ctx, rec, outcome.observation, status, reason); err == nil {
				return
			} else {
				log.Printf("settle inference %s: %v", rec.request, err)
			}
			if ctx.Err() != nil {
				return
			}
		}
	}()
	fail := func(code int, msg string) { reason = msg; identity.PublicError(w, code, msg) }
	requested, _ := p["model"].(string)
	if strings.TrimSpace(requested) == "" {
		fail(503, "Resource-mode scheduling is unavailable on this orchestrator")
		return
	}
	choices, bad := localChoices(r.Context(), a.DB, key, r.Header, requested)
	if bad != nil {
		fail(bad.code, bad.text)
		return
	}
	providers := make([]int64, 0, len(choices))
	for _, d := range choices {
		providers = append(providers, d.provider)
	}
	model := choices[0].name
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	queueTimeout := a.QueueTimeout
	if queueTimeout <= 0 {
		queueTimeout = 20 * time.Minute
	}
	if clientTimeout > 0 {
		queueTimeout = clientTimeout
	}
	acquire, stop := context.WithTimeout(r.Context(), queueTimeout)
	lease, err := a.Workers.AcquireQueued(acquire, providers, model, requestWindow(p), choices[0].priority)
	stop()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			status = "timeout"
		}
		fail(503, "No ready GPU lane before the request deadline")
		return
	}
	defer lease.Release()
	// Authorization, maintenance and the requested policy may have changed while
	// the request was waiting for capacity. Revalidate before spending its quota.
	fresh, bad := localChoices(r.Context(), a.DB, key, r.Header, requested)
	if bad != nil {
		fail(bad.code, bad.text)
		return
	}
	var modelID int64
	for _, d := range fresh {
		if d.provider == lease.Provider && d.name == model {
			modelID = d.model
			break
		}
	}
	if modelID == 0 {
		fail(404, "Selected local deployment is no longer available for this key")
		return
	}
	admitted, message := a.quota.admit(key, time.Now())
	if err := store.routed(r.Context(), rec, modelID, lease.Provider, admitted); err != nil {
		fail(503, "Usage database unavailable")
		return
	}
	if !admitted {
		w.Header().Set("Retry-After", "60")
		fail(429, message)
		return
	}
	w.Header().Set("X-Request-ID", rec.request)
	w.Header().Set("X-Logos-ETTFT-Tier", "warm")
	p["model"] = model
	params := map[string]any{"lane_id": lease.Lane, "request_path": path, "payload": p}
	stream, _ := p["stream"].(bool)
	if !stream {
		ctx, stop := context.WithTimeout(r.Context(), timeout)
		frame, err := lease.Infer(ctx, params)
		stop()
		if err != nil || !frame.Success {
			fail(502, "Worker inference failed")
			return
		}
		var result struct {
			Status int             `json:"status_code"`
			Body   json.RawMessage `json:"body"`
		}
		if json.Unmarshal(frame.Result, &result) != nil || result.Status < 100 || result.Status > 599 || len(result.Body) == 0 {
			fail(502, "Invalid worker response")
			return
		}
		if result.Status >= 400 {
			reason = fmt.Sprintf("Provider HTTP %d", result.Status)
		} else {
			if err := outcome.event(result.Body); err != nil {
				fail(502, "Invalid provider response")
				return
			}
			now := time.Now()
			outcome.first = &now
			status, reason = "success", ""
		}
		if outcome.full {
			outcome.response = result.Body
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(result.Status)
		_, _ = w.Write(result.Body)
		return
	}
	p["stream_options"] = map[string]any{"include_usage": true}
	idle := a.StreamIdle
	if idle <= 0 {
		idle = timeout
	}
	sent := false
	var prefix []byte
	err = lease.Stream(r.Context(), params, idle, func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		if !sent {
			prefix = append(prefix, chunk...)
			trim := bytes.TrimSpace(prefix)
			if len(prefix) > 1<<20 {
				return errors.New("invalid upstream stream prefix")
			}
			if len(trim) < 5 {
				return nil
			}
			if !bytes.HasPrefix(trim, []byte("data:")) && trim[0] != ':' {
				return nil
			}
			chunk, prefix = prefix, nil
		}
		if err := outcome.feed(chunk); err != nil {
			return err
		}
		if !sent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(200)
			sent = true
		}
		if _, err := w.Write(chunk); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	})
	if err == nil {
		err = outcome.end()
	}
	if err != nil {
		reason = err.Error()
		if !sent {
			var provider *worker.StreamError
			if errors.As(err, &provider) && provider.Status >= 400 && provider.Status <= 599 && json.Valid(provider.Body) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(provider.Status)
				_, _ = w.Write(provider.Body)
			} else {
				identity.PublicError(w, 502, "GPU stream failed before the first event")
			}
		}
		return
	}
	status, reason = "success", ""
}
