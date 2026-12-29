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

	"logos.local/gateway/billingcounts"
	"logos.local/gateway/effort"
	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

type API struct {
	FirstTokens                       *FirstTokenWriter
	Candidates                        *sql.Stmt
	Ledger                            LedgerQueries
	scales                            effort.Cache[string]
	EncodeAnswer                      func(context.Context, string) ([]float32, error)
	RequestOwner                      int64
	Metrics                           *monitoring.Metrics
	Live                              *monitoring.Live
	Traces                            *monitoring.Traces
	Gateway                           *gatewayclient.Proxy
	Classifier                        *classification.LiveCatalog
	DB                                *sql.DB
	Auth                              *identity.Public
	Workers                           *worker.Registry
	ClientIP                          func(*http.Request) string
	Timeout, StreamIdle, QueueTimeout time.Duration
	quota                             localQuota
	azure                             azureCapacity
}

func (a *API) Routes(m *http.ServeMux) {
	a.imageRoutes(m)
	for uri, operation := range protocols.LocalRoutes(false) {
		m.HandleFunc("POST "+uri, func(w http.ResponseWriter, r *http.Request) {
			at := time.Now()
			if !protocols.Canonical(r) {
				identity.PublicError(w, http.StatusNotFound, "Not found")
				return
			}
			if key, ok := a.Auth.Authenticate(w, r); ok {
				a.execute(w, r, operation, key, at, false)
			}
		})
	}
	m.HandleFunc("POST /v1/web-search", func(w http.ResponseWriter, r *http.Request) {
		if !protocols.Canonical(r) {
			identity.PublicError(w, http.StatusNotFound, "Not found")
			return
		}
		if _, ok := a.Auth.Authenticate(w, r); !ok {
			return
		}
		if a.Gateway == nil {
			identity.PublicError(w, http.StatusServiceUnavailable, "Search gateway unavailable")
			return
		}
		a.Gateway.ServeHTTP(w, r)
	})
}

// ServeJob executes a local inference job on behalf of its freshly revalidated
// owner. A persisted job cannot turn into a cloud operation on recovery.
func (a *API) ServeJob(w http.ResponseWriter, r *http.Request, owner identity.Caller) {
	if op, ok := protocols.LocalOperation(r.URL.Path); ok && strings.Contains(op, "/") && r.Method == http.MethodPost && protocols.Canonical(r) {
		a.execute(w, r, op, owner, time.Now(), true)
		return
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
	choices, bad := a.choices(r.Context(), key, r.Header, strings.TrimSpace(requested), payload, "")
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

func (a *API) finishMetrics(model, provider, status string, elapsed time.Duration, counts billingcounts.Counts) {
	cached, ok := counts["prompt_cached_tokens"]
	if !ok {
		cached = counts["cached_tokens"]
	}
	a.Metrics.Finish(model, provider, status, elapsed, counts["prompt_tokens"], counts["completion_tokens"], cached)
}

// A known length lets an HTTP/1 client finish reading a non-streaming
// reply before the handler returns. Internal calls and jobs collect output
// in process, and a stream can still add frames after this write.
func prepareLocalReply(w http.ResponseWriter, r *http.Request, job bool, status, size int) bool {
	if job || r.RequestURI == "" || r.ProtoMajor != 1 || status < 200 || status == http.StatusNoContent || status == http.StatusNotModified {
		return false
	}
	if _, stream := w.(*keepaliveWriter); stream {
		return false
	}
	w.Header().Set("Content-Length", fmt.Sprint(size))
	return true
}

func (a *API) execute(w http.ResponseWriter, r *http.Request, path string, key identity.Caller, at time.Time, job bool) {
	p, raw, upload, parseError := protocols.ReadBody(w, r, path)
	if replyIfCanceled(w, r) {
		return
	}
	if parseError != nil {
		identity.PublicError(w, parseError.Code, parseError.Message)
		return
	}
	var err error
	if field := protocols.StatefulReference(p); field != "" {
		identity.PublicError(w, 400, protocols.StatelessError(field))
		return
	}
	requested, isName := p["model"].(string)
	if value := p["model"]; value != nil && !isName {
		identity.PublicError(w, 400, "model must be a string")
		return
	}
	if !job && path == "v1/messages" && hasServerWebSearch(p) {
		if a.Gateway == nil {
			identity.PublicError(w, 503, "Search gateway unavailable")
			return
		}
		q := r.Clone(r.Context())
		q.Body = io.NopCloser(bytes.NewReader(raw))
		q.ContentLength = int64(len(raw))
		a.Gateway.ServeHTTP(w, q)
		return
	}
	if !job && path == "v1/systemone" && a.answerDecision(w, r, raw, requested) {
		return
	}
	if job && upload == nil {
		p["stream"] = false
		delete(p, "stream_options")
		raw, err = json.Marshal(p)
		if err != nil {
			identity.PublicError(w, 400, "Invalid inference job")
			return
		}
	}
	match, served := a.cachedAnswer(w, r, key, path, raw, requested, at, requestTimeout(p["timeout_s"]))
	if served {
		return
	}
	requiredKind := ""
	if job {
		requiredKind = "logosnode"
	}
	choiceStart := time.Now()
	choices, bad := a.selectDeployments(r.Context(), key, r.Header, strings.TrimSpace(requested), p, requiredKind, true)
	choiceTime := time.Since(choiceStart)
	if replyIfCanceled(w, r) {
		return
	}
	if bad == nil && choices[0].kind == "cloud" {
		a.forwardCloud(w, r, key.ID, p, upload, requested, choices[0])
		return
	}
	clientTimeout := requestTimeout(p["timeout_s"])
	store := ledger{db: a.DB, queries: a.Ledger, owner: a.RequestOwner, route: a.observeQueue(choices)}
	ip := ""
	if a.ClientIP != nil {
		ip = a.ClientIP(r)
	}
	logStart := time.Now()
	rec, err := store.begin(r.Context(), key, r, raw, ip, at, clientTimeout)
	if err != nil {
		if replyIfCanceled(w, r) {
			return
		}
		log.Printf("start inference ledger: %v", err)
		identity.PublicError(w, 503, "Usage database unavailable")
		return
	}
	if match != nil {
		_, err := a.DB.ExecContext(r.Context(), `UPDATE log_entry SET cache_hit=false,cache_nearest_entry_id=nullif($2,0),cache_similarity=CASE WHEN $2=0 THEN NULL ELSE $3::real END,cache_top_k_agreed=CASE WHEN $2=0 THEN NULL ELSE $4::boolean END WHERE id=$1`, rec.id, match.Entry, match.Score, match.Agreed)
		if err != nil {
			log.Print("cannot record answer-cache miss")
		}
	}
	trace := a.Traces.Begin(rec.request, at)
	a.Traces.Add(trace, "db.log_entry", time.Since(logStart), 1)
	a.Traces.Add(trace, "routing.resolve", choiceTime, 1)
	defer a.Traces.Finish(trace)
	outcome := tracking{full: rec.level == "FULL", path: path}
	var limits localLimits
	var flushReply bool
	status, reason := "error", "Request interrupted"
	metricModel, metricProvider := "", ""
	a.Metrics.Begin()
	defer func() {
		a.finishMetrics(metricModel, metricProvider, status, time.Since(at), outcome.counts)
	}()
	defer func() {
		now := time.Now()
		if status == "success" || outcome.disconnected {
			outcome.addQuantities(p)
		}
		tokens := outcome.counts["total_tokens"]
		if tokens == 0 {
			tokens = outcome.counts["prompt_tokens"] + outcome.counts["completion_tokens"]
		}
		a.quota.record(limits, tokens, now)
		if flushReply {
			// A small HTTP/1 response can stay buffered until the handler returns.
			// Release it after quota accounting, before the final database writes.
			_ = http.NewResponseController(w).Flush()
		}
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
	fail := func(code int, msg string) {
		if replyIfCanceled(w, r) {
			status, reason = "error", "Client disconnected before the response was ready"
			outcome.interruptedBeforeDispatch = outcome.called == nil
			return
		}
		reason = msg
		identity.PublicError(w, code, msg)
	}
	if bad != nil {
		fail(bad.code, bad.text)
		return
	}
	providers := make([]int64, 0, len(choices))
	for _, d := range choices {
		providers = append(providers, d.provider)
	}
	model := choices[0].name
	// Whisper always returns a complete transcript, including through an alias.
	stream := protocols.PrepareLocalStream(p, upload, !job && !isWhisper(requested, model))
	// Internal gRPC calls use a synthetic request without a RequestURI.
	if stream && r.RequestURI != "" && supportsKeepalive(path, requested, model) {
		streamWriter, pending := startKeepalive(w, r, path, rec.request)
		defer streamWriter.close()
		w, r = streamWriter, pending
	}
	rec.requested = requestedAlias(r.Context(), requested, model)
	promptTokens := promptEstimate(p)
	a.Live.Start(rec.request, model, int64(promptTokens), at)
	defer a.Live.Finish(rec.request)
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
	beforeQueue := a.readiness(providers, model, promptTokens)
	_, modelDepth := a.Workers.QueueDepth(model)
	store.route.capture(choices, beforeQueue, modelDepth)
	for _, d := range choices {
		if _, ok := beforeQueue[d.provider]; !ok {
			a.Metrics.Unavailable(d.name, d.providerName)
		}
	}
	track := a.Workers.Track(rec.request, choices[0].model, providers[0], key.ID, choices[0].priority.Value)
	defer track.Finish()
	acquire = a.Workers.WithPrefix(acquire, key.ID, choices[0].model, p)
	window := requestWindow(p, promptTokens)
	queueStart := time.Now()
	peers := worker.PeerRouting{QueueEstimates: beforeQueue, PromptTokens: promptTokens, Completion: !stream && upload == nil, MultipleModels: choices[0].multipleModels}
	lease, err := a.Workers.AcquireQueued(acquire, providers, model, window, choices[0].priority, peers)
	a.Traces.Add(trace, "scheduler.acquire", time.Since(queueStart), 1)
	stop()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			status = "timeout"
			a.Metrics.SchedulingDecision("timeout")
		} else {
			a.Metrics.SchedulingDecision("no_capacity")
		}
		fail(503, "No ready GPU lane before the request deadline")
		return
	}
	track.Start(lease.Provider)
	a.recordLatentDemand(choices[0].latentDemand)
	store.route.scheduled, _ = a.Workers.QueueDepth(model)
	defer lease.Release()
	// Authorization, maintenance and the requested policy may have changed while
	// the request was waiting for capacity. Revalidate before spending its quota.
	recheck := r.Header.Clone()
	recheck.Set("X-Logos-Gateway-Local-Deployment", fmt.Sprintf("%d/%d", choices[0].model, lease.Provider))
	fresh, bad := a.choices(r.Context(), key, recheck, model, p, "logosnode")
	if bad != nil {
		fail(bad.code, bad.text)
		return
	}
	var modelID, totalVRAMMB int64
	for _, d := range fresh {
		if d.provider == lease.Provider && d.name == model {
			modelID, totalVRAMMB = d.model, d.totalVRAMMB
			metricModel, metricProvider = d.name, d.providerName
			break
		}
	}
	if modelID == 0 {
		fail(404, "Selected local deployment is no longer available for this key")
		return
	}
	limits = limitsFor(key)
	admitted, message := a.quota.admit(limits, time.Now())
	prediction := predictionFor(lease, metricProvider, choices, beforeQueue)
	if err := store.routed(r.Context(), rec, modelID, lease.Provider, admitted, prediction.state.ColdStart()); err != nil {
		fail(503, "Usage database unavailable")
		return
	}
	if !admitted {
		w.Header().Set("Retry-After", "60")
		fail(429, message)
		return
	}
	outcome.availableVRAMMB = lease.AvailableVRAMMB(totalVRAMMB)
	outcome.utilizationAtArrival = lease.UtilizationAtArrival
	a.Metrics.Scheduled(metricModel, metricProvider, prediction.state.ColdStart())
	a.Metrics.SchedulingDecision("scheduled")
	a.Metrics.Prediction(metricModel, prediction.provider, prediction.state)
	w.Header().Set("X-Request-ID", rec.request)
	decisionHeaders(w.Header(), prediction.state)
	p["model"] = laneModel(r.Context(), model)
	protocols.PrepareLocal(path, p)
	format := ""
	if upload != nil {
		upload.Set("model", model)
		requestFormat, _ := p["response_format"].(string)
		format = billingcounts.WhisperFormat(strings.TrimPrefix(path, "v1/"), requested, model, requestFormat, stream)
		if format != "" {
			upload.Set("response_format", "verbose_json")
		}
		p = upload.WorkerPayload()
	}
	if stream {
		defer func() {
			if outcome.first != nil {
				a.Metrics.FirstContent(metricProvider, prediction.state, outcome.first.Sub(queueStart), prediction.rerouted)
			}
		}()
	}
	effort := a.prepareEffort(model, p, &rec)
	params := map[string]any{"lane_id": lease.Lane, "request_path": path, "payload": p}
	if !stream {
		ctx, stop := context.WithTimeout(r.Context(), timeout)
		relayStart := time.Now()
		outcome.called = &relayStart
		result, problem := effort.infer(func() (worker.Frame, error) { return lease.Infer(ctx, params) })
		returned := time.Now()
		outcome.returned = &returned
		a.Traces.Add(trace, "rpc.send_command", returned.Sub(relayStart), 1)
		stop()
		if problem != nil {
			switch {
			case errors.Is(problem, context.DeadlineExceeded):
				status = "timeout"
				fail(http.StatusGatewayTimeout, "Worker inference timed out")
			case errors.Is(problem, worker.ErrOffline), errors.Is(problem, worker.ErrStale), errors.Is(problem, worker.ErrReplaced):
				fail(http.StatusServiceUnavailable, "Worker session unavailable")
			case errors.Is(problem, errInvalidWorkerResponse):
				fail(http.StatusBadGateway, errInvalidWorkerResponse.Error())
			default:
				fail(http.StatusBadGateway, "Worker inference failed")
			}
			return
		}
		for phase, v := range result.Perf {
			if len(phase) <= 96 {
				a.Traces.Add(trace, "rpc.worker."+phase, time.Duration(v.Total), v.Count)
			}
		}
		if result.Status < 400 && (upload != nil || path == "v1/audio/speech") {
			data, media, e := result.audio(&outcome, format, job)
			if e != nil {
				fail(502, "Invalid audio response")
				return
			}
			outcome.firstToken = &returned
			status, reason = "success", ""
			flushReply = prepareLocalReply(w, r, job, result.Status, len(data))
			w.Header().Set("Content-Type", media)
			w.WriteHeader(result.Status)
			_, _ = w.Write(data)
			return
		}
		if result.Status >= 400 {
			status, reason = result.failure()
		} else {
			if err := outcome.reply(result.Body); err != nil {
				fail(502, "Invalid provider response")
				return
			}
			outcome.firstToken = &returned
			if outcome.failed {
				reason = "GPU worker reported a provider error"
			} else {
				status, reason = "success", ""
			}
		}
		if outcome.full {
			outcome.response = result.Body
		}
		flushReply = prepareLocalReply(w, r, job, result.Status, len(result.Body))
		result.writeResponse(w)
		return
	}
	idle := a.StreamIdle
	if idle <= 0 {
		idle = timeout
	}
	reply := streamResponse{
		dst: w, live: a.Live, request: rec.request, usage: &outcome,
		firstTokens: a.FirstTokens, logID: rec.id,
	}
	err = reply.streamWithRetry(r.Context(), lease, model, window, params, idle, effort)
	err = reply.finish(r.Context(), err, p, upload == nil && path != "v1/audio/speech")
	if err != nil {
		reason = err.Error()
		var provider *worker.StreamError
		upstream := errors.As(err, &provider)
		if errors.Is(err, context.DeadlineExceeded) || upstream && workerTimedOut(provider.Status, provider.Message) {
			status = "timeout"
		}
		if reply.sent {
			// A terminal provider error was already delivered in the stream.
			// Abort truncated bodies so clients can distinguish them from EOF.
			if !errors.Is(err, errTerminalProviderEvent) {
				panic(http.ErrAbortHandler)
			}
			return
		}
		if replyIfCanceled(w, r) {
			outcome.interruptedBeforeDispatch = outcome.called == nil
			return
		}
		if upstream && provider.Status >= 400 && provider.Status <= 599 {
			result := laneReply{Status: provider.Status, Body: provider.Body}
			result.normalizeFailure()
			if outcome.full {
				outcome.response = result.Body
			}
			result.writeResponse(w)
		} else if status == "timeout" {
			identity.PublicError(w, http.StatusGatewayTimeout, "GPU stream timed out before the first event")
		} else {
			identity.PublicError(w, 502, "GPU stream failed before the first event")
		}
		return
	}
	status, reason = "success", ""
}
