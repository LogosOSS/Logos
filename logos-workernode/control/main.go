package main

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"slices"

	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

//go:embed public/*
var publicDocs embed.FS

func statusHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == "OPTIONS" && r.Header.Get("Access-Control-Request-Method") != "" {
			w.Header().Set("Access-Control-Allow-Methods", "DELETE, GET, HEAD, OPTIONS, PATCH, POST, PUT")
			w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	path := map[string]string{"/openapi.json": "openapi.json", "/docs": "docs.html", "/redoc": "redoc.html", "/docs/oauth2-redirect": "oauth.html"}[r.URL.Path]
	if path == "" && r.URL.Path != "/" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
		return
	}
	if r.Method != "GET" && (r.Method != "HEAD" || path == "") {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"detail":"Method Not Allowed"}`))
		return
	}
	if path == "" {
		_, _ = w.Write([]byte(`{"service":"LogosWorkerNode","version":"3.0","docs":"/docs"}`))
		return
	}
	if strings.HasSuffix(path, ".html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	b, _ := publicDocs.ReadFile("public/" + path)
	_, _ = w.Write(b)
}

var checksumPattern = regexp.MustCompile("^[0-9a-f]{7,40}$")

func checksum(path string) string {
	b, err := os.ReadFile(path)
	if s := strings.TrimSpace(string(b)); err == nil && checksumPattern.MatchString(s) {
		return s
	}
	return "unknown"
}

func (e *laneEngine) initialLanes(ctx context.Context) error {
	static := map[string]bool{}
	for _, raw := range e.cfg.StaticLanes {
		c, err := lane.Decode(raw)
		if err != nil {
			return err
		}
		if _, err := e.add(ctx, c, true); err != nil {
			return err
		}
		static[c.LaneID()] = true
	}
	var dynamic []lane.Config
	for _, raw := range e.cfg.Lanes {
		c, err := lane.Decode(raw)
		if err != nil {
			return err
		}
		if !static[c.LaneID()] {
			dynamic = append(dynamic, c)
		}
	}
	if limit := e.cfg.Worker.MaxLanes; limit > 0 && len(dynamic)+len(static) > limit {
		log.Printf("Dropping %d dynamic lanes that would exceed MAX_LANES=%d", len(dynamic), limit)
		return nil
	}
	for _, c := range dynamic {
		if _, err := e.add(ctx, c, false); err != nil {
			return err
		}
	}
	return nil
}

func run(parent context.Context, c settings.Config) error {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	e := newLaneEngine(c)
	defer func() { cancel(); wg.Wait(); e.Close() }()
	e.cacheVersions = cacheVersions()
	e.version = cmp.Or(e.cacheVersions["vllm"], "unknown")
	e.checksum = checksum("/app/BUILD_COMMIT")
	e.gpu.Poll(ctx)
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	bcfg := bridgeConfig{URL: c.Logos.URL, Key: c.Logos.Key, WorkerID: "worker", AllowInsecureHTTP: c.Logos.Insecure, Capabilities: c.Logos.Capabilities, Configured: c.Logos.Configured, AllowedMediaDomains: c.Engines.VLLM.Domains, Heartbeat: sec(c.Logos.Heartbeat), Refresh: sec(c.Logos.Refresh), Metrics: sec(c.Logos.Metrics), Reconnect: sec(c.Logos.Reconnect)}
	if err := e.syncBootstrap(ctx, bcfg); err != nil {
		return err
	}
	bcfg = bridgeSettingsFrom(e, bcfg)
	e.warmupKernels(ctx)
	e.initRAMCache()
	wg.Go(func() { e.ramLoop(ctx) })
	poll := sec(e.cfg.Worker.Poll)
	wg.Go(func() { e.gpu.Run(ctx, poll) })
	if supportsGPUHostReboot(runtime.GOOS, os.Getenv("LOGOS_WORKER_BACKEND")) {
		wg.Go(func() { e.watchdog(ctx) })
	}
	wg.Go(func() { e.recoveryLoop(ctx) })
	e.mu.Lock()
	e.enqueueModelsLocked(e.cfg.Logos.Configured)
	e.mu.Unlock()
	wg.Go(func() { e.prefetch(ctx) })
	if err := e.initialLanes(ctx); err != nil {
		return fmt.Errorf("starting configured lanes: %w", err)
	}
	if c.Logos.Enabled {
		wg.Go(func() { _ = newBridge(bcfg, e).Run(ctx) })
	}
	server := &http.Server{Addr: ":" + strconv.Itoa(c.Worker.Port), Handler: http.HandlerFunc(statusHTTP), ReadHeaderTimeout: 10 * time.Second}
	serverDone := make(chan error, 1)
	wg.Go(func() {
		if c.Worker.TLS {
			serverDone <- server.ListenAndServeTLS(c.Worker.Certificate, c.Worker.Key)
		} else {
			serverDone <- server.ListenAndServe()
		}
	})
	select {
	case err := <-serverDone:
		return err
	case <-ctx.Done():
		shutdown, done := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer done()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	c, err := settings.Load()
	if err == nil {
		err = run(ctx, c)
	}
	stop()
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
		os.Exit(1)
	}
}

// bridgeSettingsFrom takes the connection intervals and the media hosts from the settings that the engine holds after the
// bootstrap, so that the values that Logos stores reach the bridge and not only the values of config.yml.
func bridgeSettingsFrom(e *laneEngine, bcfg bridgeConfig) bridgeConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	seconds := func(n int) time.Duration { return time.Duration(n) * time.Second }
	bcfg.AllowedMediaDomains = slices.Clone(e.cfg.Engines.VLLM.Domains)
	bcfg.Heartbeat = seconds(e.cfg.Logos.Heartbeat)
	bcfg.Refresh = seconds(e.cfg.Logos.Refresh)
	bcfg.Metrics = seconds(e.cfg.Logos.Metrics)
	bcfg.Reconnect = seconds(e.cfg.Logos.Reconnect)
	return bcfg
}
