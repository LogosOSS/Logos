package main

import (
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
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Cloud provider health is derived from real relay outcomes and, for idle
// providers, from an unauthenticated probe through the relay transport.
//
// A real relay fails on a transport error, an upstream body that ends with an
// error, HTTP 401 or 403, or HTTP 500 and above. A probe fails on a transport
// error or HTTP 500 and above; it sends no credential, so 401 and 403 show a
// working transport.
//
// State rule (hysteresis against flapping):
//   - A provider is down after cloudHealthDownAfter consecutive failures,
//     counting real relays and probes alike.
//   - One real success clears the failure streak.
//   - A probe success clears a streak below the down threshold; once the
//     provider is down it takes cloudHealthProbeRecovery consecutive probe
//     successes.
//   - A probe never clears a streak that contains a real HTTP 401 or 403: the
//     probe sends no credential, so only a real success can show that the
//     provider accepts it again.
const (
	cloudHealthDownAfter     = 2
	cloudHealthProbeRecovery = 2
	cloudHealthProbeInterval = time.Minute
	cloudHealthIdleAfter     = 5 * time.Minute
	cloudHealthProbeTimeout  = 10 * time.Second
	cloudHealthLoadTimeout   = 10 * time.Second
	cloudHealthProbeBody     = 4 << 10
)

// Every model deployment of a cloud provider. Probe targets are resolved from
// the base URL and the deployment endpoint the same way relays resolve them.
// No credential is read.
const cloudHealthProvidersQuery = `SELECT p.id,coalesce(p.name,''),coalesce(p.base_url,''),coalesce(mp.endpoint,'')
 FROM providers p JOIN model_provider mp ON mp.provider_id=p.id
 WHERE p.provider_type='cloud'
 ORDER BY p.id,mp.id`

type cloudOutcome struct {
	ok bool
	// class is a fixed, short failure label. It never carries a URL, a
	// credential, request content or a provider's error text.
	class      string
	credential bool
}

type cloudProvider struct {
	id      int
	name    string
	origins []string
}

type providerHealth struct {
	name                                          string
	origins                                       []string
	lastSuccess, lastFailure, lastReal, lastProbe time.Time
	lastError                                     string
	lastProbeOK, credentialFailure                bool
	failures, probeSuccesses                      int
}

func (p *providerHealth) down() bool { return p.failures >= cloudHealthDownAfter }

func (p *providerHealth) state() string {
	switch {
	case p.down():
		return "down"
	case p.lastReal.IsZero() && p.lastProbe.IsZero():
		return "unknown"
	}
	return "up"
}

type cloudHealth struct {
	mu        sync.Mutex
	loaded    bool
	providers map[int]*providerHealth
}

func (h *cloudHealth) entry(id int) *providerHealth {
	if h.providers == nil {
		h.providers = map[int]*providerHealth{}
	}
	p := h.providers[id]
	if p == nil {
		p = &providerHealth{}
		h.providers[id] = p
	}
	return p
}

// configure replaces the set of tracked providers and keeps the history of
// providers that are still configured.
func (h *cloudHealth) configure(providers []cloudProvider) {
	h.mu.Lock()
	defer h.mu.Unlock()
	keep := make(map[int]bool, len(providers))
	for _, c := range providers {
		keep[c.id] = true
		p := h.entry(c.id)
		p.name, p.origins = c.name, c.origins
	}
	for id := range h.providers {
		if !keep[id] {
			delete(h.providers, id)
		}
	}
	h.loaded = true
}

func (h *cloudHealth) record(id int, name string, o cloudOutcome, real bool, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.entry(id)
	if p.name == "" {
		p.name = name
	}
	if real {
		p.lastReal = now
	} else {
		p.lastProbe, p.lastProbeOK = now, o.ok
	}
	if !o.ok {
		p.failures++
		p.probeSuccesses = 0
		p.lastFailure, p.lastError = now, o.class
		if real && o.credential {
			p.credentialFailure = true
		}
		return
	}
	if real {
		p.lastSuccess = now
		p.failures, p.probeSuccesses, p.credentialFailure = 0, 0, false
		return
	}
	if p.failures == 0 || p.credentialFailure {
		return
	}
	p.probeSuccesses++
	if !p.down() || p.probeSuccesses >= cloudHealthProbeRecovery {
		p.failures, p.probeSuccesses = 0, 0
	}
}

// idle lists the providers without a real outcome in cloudHealthIdleAfter.
func (h *cloudHealth) idle(now time.Time) []cloudProvider {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []cloudProvider
	for id, p := range h.providers {
		if len(p.origins) != 0 && (p.lastReal.IsZero() || now.Sub(p.lastReal) >= cloudHealthIdleAfter) {
			out = append(out, cloudProvider{id: id, name: p.name, origins: p.origins})
		}
	}
	slices.SortFunc(out, func(a, b cloudProvider) int { return a.id - b.id })
	return out
}

type cloudHealthEntry struct {
	ID                  int        `json:"id"`
	Name                string     `json:"name"`
	State               string     `json:"state"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	LastFailureAt       *time.Time `json:"last_failure_at"`
	LastError           string     `json:"last_error,omitempty"`
	LastProbeAt         *time.Time `json:"last_probe_at"`
	LastProbeOK         *bool      `json:"last_probe_ok"`
}

type cloudHealthReport struct {
	Providers []cloudHealthEntry `json:"providers"`
	Total     int                `json:"providers_total"`
	Down      int                `json:"providers_down"`
}

func reportTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func (h *cloudHealth) report() (cloudHealthReport, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := cloudHealthReport{Providers: make([]cloudHealthEntry, 0, len(h.providers))}
	for id, p := range h.providers {
		e := cloudHealthEntry{ID: id, Name: p.name, State: p.state(), ConsecutiveFailures: p.failures,
			LastSuccessAt: reportTime(p.lastSuccess), LastFailureAt: reportTime(p.lastFailure),
			LastError: p.lastError, LastProbeAt: reportTime(p.lastProbe)}
		if !p.lastProbe.IsZero() {
			ok := p.lastProbeOK
			e.LastProbeOK = &ok
		}
		if e.State == "down" {
			r.Down++
		}
		r.Providers = append(r.Providers, e)
	}
	slices.SortFunc(r.Providers, func(a, b cloudHealthEntry) int { return a.ID - b.ID })
	r.Total = len(r.Providers)
	return r, h.loaded
}

// transportOutcome classifies a failed upstream call of a real cloud relay. It
// reports false when the relay's own context ended first (caller disconnect,
// stream drain limit, batch line deadline): that error says nothing about the
// provider.
func transportOutcome(ctx context.Context, err error) (cloudOutcome, bool) {
	if ctx.Err() != nil {
		return cloudOutcome{}, false
	}
	return cloudOutcome{class: transportErrorClass(err)}, true
}

func statusOutcome(code int) cloudOutcome {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return cloudOutcome{class: fmt.Sprintf("http_%d", code), credential: true}
	case code >= 500:
		return cloudOutcome{class: fmt.Sprintf("http_%d", code)}
	}
	return cloudOutcome{ok: true}
}

// responseOutcome classifies a real cloud relay once its upstream body has
// been relayed. A failing status counts as soon as it arrives. A body that
// ended with an upstream read error is a failure. A relay that the gateway
// stopped itself (caller disconnect, drain limit, line deadline) before the
// body completed is not counted, except after a completed usage drain.
func responseOutcome(ctx context.Context, code int, rd *upstreamReader) (cloudOutcome, bool) {
	if o := statusOutcome(code); !o.ok {
		return o, true
	}
	stopped := ctx.Err() != nil && !errors.Is(context.Cause(ctx), usageDrained)
	if rd.err != nil && !errors.Is(rd.err, io.EOF) {
		if stopped {
			return cloudOutcome{}, false
		}
		return cloudOutcome{class: transportErrorClass(rd.err)}, true
	}
	if stopped {
		return cloudOutcome{}, false
	}
	return cloudOutcome{ok: true}, true
}

func transportErrorClass(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var alert tls.AlertError
	var record tls.RecordHeaderError
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.As(err, &certErr), errors.As(err, &alert), errors.As(err, &record):
		return "tls"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection_closed"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	}
	return "transport"
}

// probeOrigin reduces a provider URL to scheme and host, so that neither a
// path nor a query (which may carry a key) is ever requested or reported.
func probeOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// deploymentOrigin resolves the origin a relay for this deployment connects
// to, with the relay's own precedence of an absolute endpoint over the base URL.
func deploymentOrigin(base, endpoint string) string {
	d := deployment{base: base, endpoint: endpoint}
	if d.prepare("chat/completions", "") != nil {
		return ""
	}
	return probeOrigin(d.target)
}

type cloudDeploymentRow struct {
	id                   int
	name, base, endpoint string
}

// groupCloudProviders lists each provider once, with the distinct origins of
// its deployments in first-seen order.
func groupCloudProviders(rows []cloudDeploymentRow) []cloudProvider {
	var out []cloudProvider
	index := map[int]int{}
	for _, r := range rows {
		i, ok := index[r.id]
		if !ok {
			i = len(out)
			index[r.id] = i
			out = append(out, cloudProvider{id: r.id, name: r.name})
		}
		if origin := deploymentOrigin(r.base, r.endpoint); origin != "" && !slices.Contains(out[i].origins, origin) {
			out[i].origins = append(out[i].origins, origin)
		}
	}
	return out
}

func loadCloudProviders(ctx context.Context, db *sql.DB) ([]cloudProvider, error) {
	rows, err := db.QueryContext(ctx, cloudHealthProvidersQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []cloudDeploymentRow
	for rows.Next() {
		var r cloudDeploymentRow
		if err := rows.Scan(&r.id, &r.name, &r.base, &r.endpoint); err != nil {
			return nil, err
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return groupCloudProviders(found), nil
}

// probeOrigin sends one unauthenticated GET to a provider origin through the
// relay client, so it exercises the same proxy, TLS and protocol negotiation
// as real traffic. Any answer below HTTP 500, including 401 or 404, shows a
// working transport. HTTP 500 and above is a failure.
func (g *Gateway) probeOrigin(ctx context.Context, origin string) cloudOutcome {
	ctx, cancel := context.WithTimeout(ctx, cloudHealthProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/", nil)
	if err != nil {
		return cloudOutcome{class: "invalid_endpoint"}
	}
	req.Header.Set("User-Agent", "logos-gateway-health")
	res, err := g.client.Do(req)
	if err != nil {
		return cloudOutcome{class: transportErrorClass(err)}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, cloudHealthProbeBody))
	res.Body.Close()
	if res.StatusCode >= 500 {
		return cloudOutcome{class: fmt.Sprintf("http_%d", res.StatusCode)}
	}
	return cloudOutcome{ok: true}
}

// probeCloudProvider probes every origin the provider's deployments use. The
// provider passes only when every origin passes.
func (g *Gateway) probeCloudProvider(ctx context.Context, origins []string) cloudOutcome {
	for _, origin := range origins {
		if o := g.probeOrigin(ctx, origin); !o.ok {
			return o
		}
	}
	return cloudOutcome{ok: true}
}

func (g *Gateway) probeIdleCloudProviders(ctx context.Context, now time.Time) {
	var wg sync.WaitGroup
	for _, c := range g.cloudHealth.idle(now) {
		wg.Go(func() {
			o := g.probeCloudProvider(ctx, c.origins)
			if ctx.Err() != nil {
				return
			}
			g.cloudHealth.record(c.id, c.name, o, false, time.Now())
		})
	}
	wg.Wait()
}

func (g *Gateway) checkCloudHealth(ctx context.Context) {
	load, cancel := context.WithTimeout(ctx, cloudHealthLoadTimeout)
	providers, err := loadCloudProviders(load, g.db)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("load cloud providers for health checks: %T", err)
		}
	} else {
		g.cloudHealth.configure(providers)
	}
	g.probeIdleCloudProviders(ctx, time.Now())
}

func (g *Gateway) startCloudHealth(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(cloudHealthProbeInterval)
		defer ticker.Stop()
		for {
			g.checkCloudHealth(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (g *Gateway) cloudHealthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		reject(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !internalBearer(r) {
		reject(w, "Invalid internal authorization", http.StatusUnauthorized)
		return
	}
	report, loaded := g.cloudHealth.report()
	if !loaded {
		reject(w, "Cloud provider health is not loaded yet", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(report)
}
