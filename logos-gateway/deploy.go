package main

// A deployment of Logos replaces the database and this gateway while requests come in. Through /internal/deploy/ the
// deployer asks a running instance to hold new requests while the database is replaced, and to leave service once a
// new instance has taken over. It calls from inside the container, so only the loopback address is answered.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// A held request has to be answered before Traefik gives up on it, which it does after 60 seconds while the body
	// is unread.
	defaultHoldWait = 50 * time.Second
	// A hold ends by itself, so a deployer that dies cannot leave the gateway closed.
	defaultHoldLimit = 10 * time.Minute
	maxHoldLimit     = time.Hour
	plannedUpdate    = "Planned update: Logos is being updated. This request was not processed and is not charged. Retry in about 60 seconds."
)

type deployControl struct {
	// How long a new request waits for the end of a hold. Zero means defaultHoldWait.
	wait time.Duration
	// The batches that this instance runs.
	batches atomic.Int64

	mu sync.Mutex
	// Non-nil while new requests wait, and closed when they may go on.
	held   chan struct{}
	expiry *time.Timer
	// Cancelled while this instance is out of service. Made on first use.
	retired context.Context
	retire  context.CancelFunc
	// When each request in progress arrived.
	arrivals map[uint64]time.Time
	lastID   uint64
	// Requests that arrived after this time are not waited for. Zero means that all of them are.
	mark time.Time
}

// arrived counts a request as in progress until the returned function is called.
func (d *deployControl) arrived() func() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.arrivals == nil {
		d.arrivals = map[uint64]time.Time{}
	}
	d.lastID++
	id := d.lastID
	d.arrivals[id] = time.Now()
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.arrivals, id)
	}
}

// markNow makes the requests that are in progress now the ones to wait for. The load balancer no longer sends requests
// here when the deployer calls it, so what arrives later comes from inside the stack and does not end.
func (d *deployControl) markNow() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mark = time.Now()
}

func (d *deployControl) requests() (waiting, inFlight int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, at := range d.arrivals {
		if d.mark.IsZero() || !at.After(d.mark) {
			waiting++
		}
	}
	return waiting, len(d.arrivals)
}

// hold makes new requests wait until release, or until the limit has passed.
func (d *deployControl) hold(limit time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held == nil {
		d.held = make(chan struct{})
	}
	if d.expiry != nil {
		d.expiry.Stop()
	}
	held := d.held
	d.expiry = time.AfterFunc(limit, func() {
		if d.open(held) {
			log.Print("deployment: the hold ran out, new requests go on")
		}
	})
}

// open lets the waiting requests go on. With a channel given, it only ends the hold that the channel belongs to.
func (d *deployControl) open(only chan struct{}) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.held == nil || only != nil && d.held != only {
		return false
	}
	close(d.held)
	d.held = nil
	if d.expiry != nil {
		d.expiry.Stop()
		d.expiry = nil
	}
	return true
}

func (d *deployControl) holding() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held
}

// waitForRelease blocks while new requests are held. It reports false when the hold outlasted the limit (zero: none)
// or ctx ended first.
func (d *deployControl) waitForRelease(ctx context.Context, limit time.Duration) bool {
	held := d.holding()
	if held == nil {
		return true
	}
	var timeout <-chan time.Time
	if limit > 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-held:
		return true
	case <-timeout:
		return false
	case <-ctx.Done():
		return false
	}
}

func (d *deployControl) waitLimit() time.Duration {
	if d.wait > 0 {
		return d.wait
	}
	return defaultHoldWait
}

// retirement is cancelled when this instance leaves service.
func (d *deployControl) retirement() context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.retirementLocked()
}

func (d *deployControl) retirementLocked() context.Context {
	if d.retired == nil {
		d.retired, d.retire = context.WithCancel(context.Background())
	}
	return d.retired
}

func (d *deployControl) leave() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retirementLocked()
	d.retire()
}

// resume takes this instance back into service, for a deployment that is rolled back.
func (d *deployControl) resume() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.retired, d.retire = nil, nil
	d.mark = time.Time{}
}

func (d *deployControl) isRetired() bool { return d.retirement().Err() != nil }

// takesWork reports whether this instance may start background work of its own.
func (d *deployControl) takesWork() bool { return !d.isRetired() && d.holding() == nil }

func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (g *Gateway) serveDeploy(w http.ResponseWriter, r *http.Request, action string) {
	if !fromLoopback(r) {
		http.NotFound(w, r)
		return
	}
	method := http.MethodPost
	if action == "status" || action == "ready" {
		method = http.MethodGet
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		reject(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch action {
	case "status":
	case "ready":
		if err := g.databaseReady(r.Context()); err != nil {
			log.Printf("deployment: not ready: %v", err)
			reject(w, "Gateway database unavailable", http.StatusServiceUnavailable)
			return
		}
	case "hold":
		limit := defaultHoldLimit
		if raw := r.URL.Query().Get("seconds"); raw != "" {
			seconds, err := strconv.Atoi(raw)
			if err != nil || seconds < 1 || seconds > int(maxHoldLimit/time.Second) {
				reject(w, "Invalid hold duration", http.StatusBadRequest)
				return
			}
			limit = time.Duration(seconds) * time.Second
		}
		g.deploy.hold(limit)
		log.Printf("deployment: holding new requests for at most %s", limit)
	case "release":
		if err := g.endHold(r.Context()); err != nil {
			log.Printf("deployment: the hold stays: %v", err)
			reject(w, "Provider monthly spend limits cannot be read yet", http.StatusServiceUnavailable)
			return
		}
	case "retire":
		g.deploy.leave()
		log.Print("deployment: this instance leaves service")
	case "mark":
		g.deploy.markNow()
	case "resume":
		g.deploy.resume()
		log.Print("deployment: this instance is back in service")
	default:
		http.NotFound(w, r)
		return
	}
	g.deployStatus(w)
}

func (g *Gateway) deployStatus(w http.ResponseWriter) {
	waiting, inFlight := g.deploy.requests()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"waiting": waiting, "in_flight": inFlight, "jobs": len(g.jobs.slots), "batches": g.deploy.batches.Load(),
		"held": g.deploy.holding() != nil, "retired": g.deploy.isRetired(),
	})
}

// databaseReady runs the lookups of a request. The health check does not use the database, so a deployer asks this
// before it sends requests to a new instance.
func (g *Gateway) databaseReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := g.admission.readAuth(ctx, ""); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := g.deployments(ctx, 0, ""); err != nil {
		return err
	}
	return g.admission.refreshProviderCaps(ctx)
}

// endHold lets the held requests go on. The database was replaced meanwhile, so the idle connections to it are dropped
// and the spend limits are read again first: without them a provider with a limit refuses every request.
func (g *Gateway) endHold(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if pool := g.db.Stats().MaxOpenConnections; pool > 0 {
		g.db.SetMaxIdleConns(0)
		g.db.SetMaxIdleConns(pool)
	}
	if err := g.admission.refreshProviderCaps(ctx); err != nil {
		return err
	}
	if g.deploy.open(nil) {
		log.Print("deployment: new requests go on")
	}
	return nil
}
