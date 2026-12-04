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

// Every cloud provider with at least one model deployment. The probe target
// is the provider base URL, or an absolute deployment endpoint when the
// provider has no base URL. No credential is read.
const cloudHealthProvidersQuery = `SELECT p.id,coalesce(p.name,''),coalesce(nullif(trim(p.base_url),''),
 (SELECT min(trim(mp.endpoint)) FROM model_provider mp WHERE mp.provider_id=p.id AND trim(mp.endpoint) LIKE 'http%'),'')
 FROM providers p
 WHERE p.provider_type='cloud' AND EXISTS (SELECT 1 FROM model_provider mp WHERE mp.provider_id=p.id)
 ORDER BY p.id`

type cloudOutcome struct {
	ok bool
	// class is a fixed, short failure label. It never carries a URL, a
	// credential, request content or a provider's error text.
	class      string
	credential bool
}

type cloudProvider struct {
	id           int
	name, origin string
}

type providerHealth struct {
	name, origin                                  string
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
		p.name, p.origin = c.name, c.origin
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
		if p.origin != "" && (p.lastReal.IsZero() || now.Sub(p.lastReal) >= cloudHealthIdleAfter) {
			out = append(out, cloudProvider{id: id, name: p.name, origin: p.origin})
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

// relayOutcome classifies the upstream result of a real cloud relay. It
// reports false when the relay's own context ended first (caller disconnect,
// stream drain limit, batch line deadline): that error says nothing about the
// provider.
func relayOutcome(ctx context.Context, res *http.Response, err error) (cloudOutcome, bool) {
	if err != nil {
		if ctx.Err() != nil {
			return cloudOutcome{}, false
		}
		return cloudOutcome{class: transportErrorClass(err)}, true
	}
	switch code := res.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return cloudOutcome{class: fmt.Sprintf("http_%d", code), credential: true}, true
	case code >= 500:
		return cloudOutcome{class: fmt.Sprintf("http_%d", code)}, true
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

func loadCloudProviders(ctx context.Context, db *sql.DB) ([]cloudProvider, error) {
	rows, err := db.QueryContext(ctx, cloudHealthProvidersQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cloudProvider
	for rows.Next() {
		var c cloudProvider
		var base string
		if err := rows.Scan(&c.id, &c.name, &base); err != nil {
			return nil, err
		}
		c.origin = probeOrigin(base)
		out = append(out, c)
	}
	return out, rows.Err()
}

// probeCloudProvider sends one unauthenticated GET to the provider origin
// through the relay client, so it exercises the same proxy, TLS and protocol
// negotiation as real traffic. Any HTTP answer, including 401 or 404, shows a
// working transport.
func (g *Gateway) probeCloudProvider(ctx context.Context, origin string) cloudOutcome {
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
	return cloudOutcome{ok: true}
}

func (g *Gateway) probeIdleCloudProviders(ctx context.Context, now time.Time) {
	var wg sync.WaitGroup
	for _, c := range g.cloudHealth.idle(now) {
		wg.Go(func() {
			o := g.probeCloudProvider(ctx, c.origin)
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
