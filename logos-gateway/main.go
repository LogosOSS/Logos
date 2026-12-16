// logos-gateway serves the public inference API.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const limit = 51 << 20
const allowedMethods = "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS"

type Gateway struct {
	gpuWindows *gpuWindows
	encoder    answerEncoder
	jobs       jobRuntime
	agentState
	admission                        *admission
	exactDeployments, allDeployments *sql.Stmt
	db                               *sql.DB
	local                            *httputil.ReverseProxy
	client                           http.Client
	maxInFlight                      int64
	drainTimeout                     time.Duration
	inFlight, rejected               atomic.Int64
	cloudRequests, localRequests     atomic.Uint64
	occupancy                        relayOccupancy
	cloudHealth                      cloudHealth
	cors                             originPolicy
	deploy                           deployControl
}

type gatewayKey struct {
	id, team, user         int
	environment            *string
	level, reasoningEffort string
	input                  []byte
	cacheMiss              *cacheMatch
	budget                 budgetReservation
}

func configured(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func intSetting(name string, def int) (int, error) {
	raw := configured(name, strconv.Itoa(def))
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%s must be a nonnegative integer", name)
	}
	return v, nil
}

func postgresDSN() string {
	// lib/pq also accepts a complete connection string for installations using a socket or client certificates.
	if v := os.Getenv("GO_GATEWAY_POSTGRES_DSN"); v != "" {
		return v
	}
	u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(configured("DB_HOST", "localhost"), configured("DB_PORT", "5432")), Path: "/" + configured("DB_NAME", "logosdb"), User: url.UserPassword(configured("DB_USER", "postgres"), os.Getenv("DB_PASSWORD"))}
	q := url.Values{"sslmode": []string{configured("PGSSLMODE", "disable")}}
	u.RawQuery = q.Encode()
	return u.String()
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	life, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dsn := postgresDSN()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	pool, err := intSetting("GO_GATEWAY_DB_POOL_SIZE", 10)
	if err != nil || pool == 0 {
		return errors.New("GO_GATEWAY_DB_POOL_SIZE must be positive")
	}
	db.SetMaxOpenConns(pool)
	db.SetMaxIdleConns(pool)
	a := newAdmission(db, configured("GO_GATEWAY_REDIS_ADDR", net.JoinHostPort(configured("REDIS_HOST", "localhost"), configured("REDIS_PORT", "6379"))))
	ctx, cancel := context.WithTimeout(life, 10*time.Second)
	defer cancel()
	if a.keyStatement, err = db.PrepareContext(ctx, quotaQuery); err != nil {
		return fmt.Errorf("prepare key lookup: %w", err)
	}
	defer a.keyStatement.Close()
	exact, err := db.PrepareContext(ctx, exactDeploymentQuery)
	if err != nil {
		return fmt.Errorf("prepare named deployment lookup: %w", err)
	}
	defer exact.Close()
	all, err := db.PrepareContext(ctx, allDeploymentsQuery)
	if err != nil {
		return fmt.Errorf("prepare alias lookup: %w", err)
	}
	defer all.Close()
	maxOwned, err := intSetting("LOGOS_GATEWAY_MAX_IN_FLIGHT", 0)
	if err != nil {
		return err
	}
	drain, err := intSetting("LOGOS_STREAM_DRAIN_TIMEOUT_SECONDS", 120)
	if err != nil {
		return err
	}
	asyncTimeout, err := intSetting("LOGOS_GATEWAY_ASYNC_TIMEOUT_MS", 1800000)
	if err != nil {
		return err
	}
	holdWait, err := intSetting("LOGOS_GATEWAY_DEPLOY_WAIT_SECONDS", int(defaultHoldWait/time.Second))
	if err != nil {
		return err
	}
	localURL := configured("LOGOS_ORCHESTRATOR_URL", os.Getenv("GO_GATEWAY_ORCHESTRATOR_URL"))
	local, err := orchestratorProxy(localURL)
	if err != nil {
		return err
	}
	tr := newTransport()
	tr.ResponseHeaderTimeout = 10 * time.Minute
	g := &Gateway{db: db, admission: a, exactDeployments: exact, allDeployments: all, local: local,
		client:      http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		maxInFlight: int64(maxOwned), drainTimeout: time.Duration(drain) * time.Second, cors: parseOrigins(os.Getenv("LOGOS_CORS_ALLOWED_ORIGINS"))}
	g.deploy.wait = time.Duration(holdWait) * time.Second
	a.start(life)
	go a.keys.listen(life, dsn)
	if local != nil {
		g.gpuWindows = newGPUWindows(life, localURL, os.Getenv("LOGOS_INTERNAL_SECRET"), local.Transport)
	}
	g.startBatches(life)
	g.startCloudQueue(life)
	g.startCloudHealth(life)
	if err := g.startJobs(life); err != nil {
		return err
	}
	server := gatewayServer(configured("GO_GATEWAY_LISTEN", ":8081"), g, time.Duration(asyncTimeout)*time.Millisecond)
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	select {
	case err := <-errCh:
		return err
	case <-life.Done():
		shutdown, end := context.WithTimeout(context.WithoutCancel(life), max(30*time.Second, g.drainTimeout))
		defer end()
		return server.Shutdown(shutdown)
	}
}

// A context deadline stops upstream work. Matching socket deadlines also
// interrupt blocked request-body reads and response writes on slow clients.
func gatewayServer(addr string, handler http.Handler, timeout time.Duration) *http.Server {
	return &http.Server{
		Addr: addr, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: timeout, WriteTimeout: timeout,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if timeout > 0 {
				ctx, done := context.WithTimeout(r.Context(), timeout)
				defer done()
				r = r.WithContext(ctx)
			}
			handler.ServeHTTP(w, r)
		}),
	}
}

func newTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	// Providers and the orchestrator both receive HTTP/1.1, including over TLS.
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	// Clone may inherit the default transport's initialized HTTP/2 ALPN list.
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{}
	}
	tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	tr.MaxIdleConnsPerHost = 32
	tr.DisableCompression = true
	return tr
}

func orchestratorProxy(target string) (*httputil.ReverseProxy, error) {
	if strings.TrimSpace(target) == "" {
		return nil, nil
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(target), "/"))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !(u.Scheme == "http" || u.Scheme == "https") {
		return nil, errors.New("invalid LOGOS_ORCHESTRATOR_URL")
	}
	tr := newTransport()
	// Internal inference carries Logos credentials directly to the configured orchestrator.
	tr.Proxy = nil
	return &httputil.ReverseProxy{Transport: tr, FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(u)
		// The parsed form is not needed here. Preserve the caller's raw repeated query parameters.
		r.Out.URL.RawQuery = r.In.URL.RawQuery
		// Restore the end-to-end headers Rewrite removed, including the authenticated key and
		// forwarded metadata. The same exclusions apply in both directions, including field names
		// nominated by Connection.
		r.Out.Header = make(http.Header)
		copyHeaders(r.Out.Header, r.In.Header)
		r.Out.Header.Del("Proxy-Connection")
		r.Out.Header.Del(localDeploymentHeader)
		if pin, ok := r.In.Context().Value(localDeploymentKey{}).(string); ok {
			r.Out.Header.Set(localDeploymentHeader, pin)
		}
		r.Out.Header.Del(batchPriorityHeader)
		if id, ok := r.In.Context().Value(batchPriorityKey{}).(int); ok {
			if secret := os.Getenv("LOGOS_INTERNAL_SECRET"); secret != "" {
				r.Out.Header.Set(batchPriorityHeader, batchPrioritySignature(secret, id))
			}
		}
	}, ModifyResponse: func(res *http.Response) error {
		forwarded := make(http.Header)
		copyHeaders(forwarded, res.Header)
		res.Header = forwarded
		res.Trailer = nil
		return nil
	}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		reject(w, "Could not reach the orchestrator", http.StatusBadGateway)
	}}, nil
}

func key(h http.Header) string {
	for _, n := range []string{"logos_key", "logos-key"} {
		if s := strings.TrimSpace(h.Get(n)); s != "" {
			return s
		}
	}
	a := h.Get("Authorization")
	if len(a) > 7 && strings.EqualFold(a[:7], "Bearer ") {
		return strings.TrimSpace(a[7:])
	}
	return strings.TrimSpace(h.Get("X-Api-Key"))
}

const localDeploymentHeader = "X-Logos-Gateway-Local-Deployment"

type localDeploymentKey struct{}

// The reverse proxy writes this selector after removing fields supplied by the client.
func (g *Gateway) proxySelectedLocal(w http.ResponseWriter, r *http.Request, d deployment) {
	selector := strconv.Itoa(d.provider)
	if len(d.localCandidates) != 0 {
		ids := make([]string, len(d.localCandidates))
		for i, id := range d.localCandidates {
			ids[i] = strconv.Itoa(id)
		}
		selector = "~" + strings.Join(ids, ",")
	}
	pin := strconv.Itoa(d.model) + "/" + selector
	g.proxyLocal(w, r.WithContext(context.WithValue(r.Context(), localDeploymentKey{}, pin)))
}

func (g *Gateway) proxyLocal(w http.ResponseWriter, r *http.Request) {
	if r.Context().Value(cloudJobKey{}) != nil {
		reject(w, "Selected cloud deployment is no longer available", 409)
		return
	}
	if g.local == nil {
		reject(w, "logos.orchestrator.url is not configured", 503)
		return
	}
	g.localRequests.Add(1)
	g.local.ServeHTTP(preserveCORS(w), r)
}

func (g *Gateway) acquire() bool {
	if g.tryAcquire() {
		return true
	}
	g.rejected.Add(1)
	return false
}

func (g *Gateway) tryAcquire() bool {
	for {
		n := g.inFlight.Load()
		if g.maxInFlight > 0 && n >= g.maxInFlight {
			return false
		}
		if g.inFlight.CompareAndSwap(n, n+1) {
			return true
		}
	}
}
func (g *Gateway) release() { g.inFlight.Add(-1) }

type relayOccupancy struct {
	sync.Mutex
	active, peak, admitted int64
}

func (g *Gateway) relayStarted() {
	o := &g.occupancy
	o.Lock()
	o.active++
	o.admitted++
	o.peak = max(o.peak, o.active)
	o.Unlock()
}
func (g *Gateway) relayFinished() { o := &g.occupancy; o.Lock(); o.active--; o.Unlock() }

func (g *Gateway) relayStats(w http.ResponseWriter, reset bool) {
	o := &g.occupancy
	o.Lock()
	if reset {
		o.peak = o.active
		o.admitted = 0
	}
	active, peak, admitted := o.active, o.peak, o.admitted
	o.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"active": active, "peak_concurrent_relays": peak, "admitted": admitted,
		"in_flight": g.inFlight.Load(), "limit": g.maxInFlight, "limit_enabled": g.maxInFlight > 0, "rejected_total": g.rejected.Load(),
		"executor_kind": "goroutine", "cloud_total": g.cloudRequests.Load(), "orchestrator_total": g.localRequests.Load()})
}

func reject(w http.ResponseWriter, message string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"detail": message})
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	arrived := time.Now()
	path := r.URL.EscapedPath()
	if path == "/health" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		// An instance that leaves service reports itself unhealthy, so the load balancer stops sending requests to it.
		if g.deploy.isRetired() {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
		return
	}
	if action, ok := strings.CutPrefix(path, "/internal/deploy/"); ok {
		g.serveDeploy(w, r, action)
		return
	}
	if path == "/internal/batch_credentials" {
		g.issueBatchCredential(w, r)
		return
	}
	if path == "/internal/nightly-proposal" {
		g.nightlyProposal(w, r)
		return
	}
	if path == "/internal/provider-spend/status" {
		g.providerSpendStatus(w, r)
		return
	}
	if path == "/internal/cloud_health" {
		g.cloudHealthStatus(w, r)
		return
	}
	if path == "/internal/gateway_relay_stats" && r.Method == http.MethodGet {
		g.relayStats(w, false)
		return
	}
	if path == "/internal/gateway_relay_stats/reset" && r.Method == http.MethodPost {
		g.relayStats(w, true)
		return
	}
	if !inferencePath(path) {
		http.NotFound(w, r)
		return
	}
	if !publicMethod(r.Method) {
		w.Header().Set("Allow", allowedMethods)
		reject(w, "Method not allowed", 405)
		return
	}
	if !cleanPath(path) {
		reject(w, "Invalid request path", 400)
		return
	}
	if g.cors.handle(w, r) {
		return
	}
	// While the database is replaced, new requests wait here: every later step needs it.
	if !g.deploy.waitForRelease(r.Context(), g.deploy.waitLimit()) {
		w.Header().Set("Retry-After", "60")
		reject(w, plannedUpdate, 503)
		return
	}
	defer g.deploy.arrived()()
	if g.serveAgent(w, r) {
		return
	}
	if !g.acquire() {
		reject(w, "Gateway capacity exhausted", 503)
		return
	}
	defer g.release()
	k, policy, err := g.admission.auth(r.Context(), key(r.Header))
	if errors.Is(err, sql.ErrNoRows) && isBatchRoute(path) {
		k, policy, err = g.batchCredentialAuth(r.Context(), key(r.Header))
	}
	if errors.Is(err, sql.ErrNoRows) {
		reject(w, "Invalid or missing API key", 401)
		return
	}
	if err != nil {
		log.Printf("authenticate: %v", err)
		reject(w, "Gateway database unavailable", 503)
		return
	}
	bodyLimit := int64(limit)
	if r.Method == http.MethodPost && batchPath(path) == "files" {
		bodyLimit = int64(batchSetting("LOGOS_MAX_BATCH_REQUEST_BYTES", limit))
	}
	reader := http.MaxBytesReader(w, r.Body, bodyLimit)
	body, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			reject(w, fmt.Sprintf("Request body exceeds %d bytes", bodyLimit), 413)
		} else {
			reject(w, "Could not read request body", 400)
		}
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	k.level = effectiveLogLevel(r.Header, k.level)
	if g.serveBatch(w, r, k, policy, body, arrived) || g.handleJob(w, r, k, body) || g.serveWebSearch(w, r, body) || g.serveCatalog(w, r, k) {
		return
	}
	g.serveModel(w, r, k, policy, body, arrived)
}

func (g *Gateway) serveModel(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, body []byte, arrived time.Time) {
	op := cloudOperation(r.URL.EscapedPath(), r.Method)
	if op == "" {
		reject(w, "Not found", 404)
		return
	}
	fields, err := inferenceFields(op, r.Header.Get("Content-Type"), body)
	if err != nil {
		reject(w, err.Error(), 400)
		return
	}
	if what := statefulReference(fields); what != "" {
		reject(w, what+" is not supported: Logos does not keep conversation state at the provider. Send the full conversation in 'input' instead.", 400)
		return
	}
	model := strings.TrimSpace(jsonText(fields["model"]))
	if model == "" || orchestratorModel(model) {
		g.proxyLocal(w, r)
		return
	}
	d, denied := g.namedDeployment(r.Context(), k, r.Header, model, op)
	if denied != nil {
		reject(w, denied.message, denied.status)
		return
	}
	if !d.direct() {
		g.proxySelectedLocal(w, r, d)
		return
	}
	if model != d.name {
		d.requestModel = d.name
	}
	if op == "messages" && g.serveMessageSearch(w, r, k, policy, d, fields, body, arrived) {
		return
	}
	g.forwardNamed(w, r, k, policy, d, fields, body, arrived, op)
}

func (g *Gateway) forwardNamed(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, d deployment, fields object, body []byte, arrived time.Time, op string) {
	var denied *admissionFailure
	k.reasoningEffort = reasoningEffort(fields)
	k.input = body
	if g.serveCached(w, r, &k, d, fields, op, arrived) {
		return
	}
	d.extraHeaders, denied = g.imageHeaders(r.Context(), k.id, &d, fields)
	if denied == nil {
		k.budget, denied = g.admission.check(r.Context(), k, policy, d, len(body))
	}
	if denied != nil {
		if err := g.admission.recordRejection(k, d, denied); err != nil {
			log.Printf("record rejected request: %v", err)
		}
		reject(w, denied.message, denied.status)
		return
	}
	err := d.prepare(op, r.URL.RawQuery)
	if err != nil {
		denied = &admissionFailure{status: 502, message: "Invalid provider endpoint", cause: err}
		if err := g.admission.recordRejection(k, d, denied); err != nil {
			log.Printf("record provider configuration failure: %v", err)
		}
		reject(w, denied.message, denied.status)
		return
	}
	outbound, err := cloudRequest(r, op, fields, body, &d)
	if err != nil {
		denied = &admissionFailure{status: 400, message: err.Error(), cause: err}
		if err := g.admission.recordRejection(k, d, denied); err != nil {
			log.Printf("record invalid stream options: %v", err)
		}
		reject(w, denied.message, denied.status)
		return
	}
	g.cloudRequests.Add(1)
	if err := g.cloud(w, r, k, d, outbound, arrived, bodyStream(fields)); err != nil {
		// cloud() logs pre-response relay failures with their diagnosis.
		var logged relayLogged
		if !errors.As(err, &logged) {
			log.Printf("cloud forward failed (provider %d): %T", d.provider, err)
		}
	}
}
