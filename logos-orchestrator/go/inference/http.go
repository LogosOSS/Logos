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
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

type API struct {
	Gateway                           *gatewayclient.Proxy
	Classifier                        *classification.LiveCatalog
	DB                                *sql.DB
	Auth                              *identity.Public
	Workers                           *worker.Registry
	ClientIP                          func(*http.Request) string
	Timeout, StreamIdle, QueueTimeout time.Duration
	quota                             localQuota
}

var publicPaths = protocols.LocalOperations()

func (a *API) Routes(m *http.ServeMux) {
	for _, path := range publicPaths {
		for _, prefix := range []string{"/v1/", "/openai/"} {
			m.HandleFunc("POST "+prefix+path, func(w http.ResponseWriter, r *http.Request) {
				at := time.Now()
				if strings.Contains(r.URL.EscapedPath(), "%") {
					identity.PublicError(w, 404, "Not found")
					return
				}
				key, ok := a.Auth.Authenticate(w, r)
				if ok {
					a.execute(w, r, "v1/"+path, key, at, false)
				}
			})
		}
	}
}

// ServeJob executes a local inference job on behalf of its freshly revalidated
// owner. A persisted job cannot turn into a cloud operation on recovery.
func (a *API) ServeJob(w http.ResponseWriter, r *http.Request, owner identity.Caller) {
	if r.Method == http.MethodPost && !strings.Contains(r.URL.EscapedPath(), "%") {
		for _, path := range publicPaths {
			if r.URL.Path == "/v1/"+path || r.URL.Path == "/openai/"+path {
				a.execute(w, r, "v1/"+path, owner, time.Now(), true)
				return
			}
		}
	}
	identity.PublicError(w, 404, "Unknown local inference job operation")
}

func (a *API) JobTarget(r *http.Request, key identity.Caller, payload map[string]any) (model string, modelID, providerID int64, cloud bool, code int, message string) {
	if field := protocols.StatefulReference(payload); field != "" {
		return "", 0, 0, false, 400, protocols.StatelessError(field)
	}
	requested, isName := payload["model"].(string)
	if payload["model"] != nil && !isName {
		return "", 0, 0, false, 400, "model must be a string"
	}
	choices, bad := a.localChoices(r.Context(), key, r.Header, strings.TrimSpace(requested), payload, false)
	if bad != nil {
		return "", 0, 0, false, bad.code, bad.text
	}
	d := choices[0]
	id := d.provider
	if len(choices) > 1 && d.kind == "logosnode" {
		id = 0
	}
	return d.name, d.model, id, d.kind == "cloud", 0, ""
}

func (a *API) execute(w http.ResponseWriter, r *http.Request, path string, key identity.Caller, at time.Time, job bool) {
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
	if field := protocols.StatefulReference(p); field != "" {
		identity.PublicError(w, 400, protocols.StatelessError(field))
		return
	}
	requested, isName := p["model"].(string)
	if value := p["model"]; value != nil && !isName {
		identity.PublicError(w, 400, "model must be a string")
		return
	}
	if job {
		p["stream"] = false
		delete(p, "stream_options")
		raw, err = json.Marshal(p)
		if err != nil {
			identity.PublicError(w, 400, "Invalid inference job")
			return
		}
	}
	choices, bad := a.localChoices(r.Context(), key, r.Header, strings.TrimSpace(requested), p, job)
	if bad == nil && choices[0].kind == "cloud" {
		if a.Gateway == nil || strings.HasPrefix(strings.ToLower(choices[0].name), "logos-v") {
			identity.PublicError(w, 503, "Cloud routing unavailable")
			return
		}
		// The gateway revalidates the named, policy-filtered deployment and
		// owns the ledger for the entire call, including partial streams.
		p["model"] = choices[0].name
		body, err := json.Marshal(p)
		if err != nil {
			identity.PublicError(w, 400, "Invalid inference request")
			return
		}
		forwarded := r.Clone(r.Context())
		if choices[0].pinCloud {
			forwarded.Header.Set("X-Logos-Provider", strconv.FormatInt(choices[0].provider, 10))
		}
		forwarded.Body = io.NopCloser(bytes.NewReader(body))
		forwarded.ContentLength = int64(len(body))
		forwarded.GetBody = nil
		a.Gateway.ServeHTTP(w, forwarded)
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
	outcome := tracking{full: rec.level == "FULL", path: path}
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
	beforeQueue := a.readiness(providers, model)
	track := a.Workers.Track(rec.request, choices[0].model, providers[0], key.ID, choices[0].priority.Value)
	defer track.Finish()
	acquire = a.Workers.WithPrefix(acquire, key.ID, choices[0].model, p)
	lease, err := a.Workers.AcquireQueued(acquire, providers, model, requestWindow(p), choices[0].priority)
	stop()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			status = "timeout"
		}
		fail(503, "No ready GPU lane before the request deadline")
		return
	}
	track.Start(lease.Provider)
	defer lease.Release()
	// Authorization, maintenance and the requested policy may have changed while
	// the request was waiting for capacity. Revalidate before spending its quota.
	recheck := r.Header.Clone()
	recheck.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/%d", choices[0].model, lease.Provider))
	fresh, bad := a.localChoices(r.Context(), key, recheck, model, p, true)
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
	if err := store.routed(r.Context(), rec, modelID, lease.Provider, admitted, beforeQueue[lease.Provider].Tier == "cold"); err != nil {
		fail(503, "Usage database unavailable")
		return
	}
	if !admitted {
		w.Header().Set("Retry-After", "60")
		fail(429, message)
		return
	}
	w.Header().Set("X-Request-ID", rec.request)
	decisionHeaders(w.Header(), beforeQueue[lease.Provider])
	p["model"] = model
	protocols.PrepareLocal(path, p)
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
			if outcome.failed {
				reason = "GPU worker reported a provider error"
			} else {
				status, reason = "success", ""
			}
		}
		if outcome.full {
			outcome.response = result.Body
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(result.Status)
		_, _ = w.Write(result.Body)
		return
	}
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
			if !bytes.HasPrefix(trim, []byte("data:")) && !bytes.HasPrefix(trim, []byte("event:")) && trim[0] != ':' {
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
