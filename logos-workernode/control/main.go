package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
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

func vllmVersion() string {
	for _, root := range []string{os.Getenv("VIRTUAL_ENV"), "/opt/venv", "/usr/local", "/usr"} {
		if root == "" {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(root, "lib", "python*", "site-packages", "vllm-*.dist-info", "METADATA"))
		for _, path := range files {
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			for line := range strings.SplitSeq(string(b), "\n") {
				if line == "" {
					break
				}
				if v, ok := strings.CutPrefix(line, "Version: "); ok {
					return strings.TrimSpace(v)
				}
			}
		}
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
	e.version = vllmVersion()
	e.checksum = checksum("/app/BUILD_COMMIT")
	e.gpu.Poll(ctx)
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	bcfg := bridgeConfig{URL: c.Logos.URL, Key: c.Logos.Key, WorkerID: "worker", AllowInsecureHTTP: c.Logos.Insecure, Capabilities: c.Logos.Capabilities, Configured: c.Logos.Configured, AllowedMediaDomains: c.Engines.VLLM.Domains, Heartbeat: sec(c.Logos.Heartbeat), Refresh: sec(c.Logos.Refresh), Metrics: sec(c.Logos.Metrics), Reconnect: sec(c.Logos.Reconnect)}
	if err := e.syncBootstrap(ctx, bcfg); err != nil {
		return err
	}
	poll := sec(e.cfg.Worker.Poll)
	wg.Go(func() { e.gpu.Run(ctx, poll) })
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
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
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
	defer stop()
	c, err := settings.Load()
	if err == nil {
		err = run(ctx, c)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Print(err)
		os.Exit(1)
	}
}
