// Command worker maintains the outbound connection between a dedicated Docker engine and Agent Core.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const healthFile = "/run/logos-agent-worker/heartbeat"

type config struct {
	identity, artifacts, state, workspace, localNet, cloudNet, egressNet, artVolume, stateVolume string
	defaultMB, budgetMB, maxParallel                                                             int
	screenshotLimit                                                                              int64
	hostShare, startLoad, pauseLoad                                                              float64
	scheduler                                                                                    time.Duration
}

func envInt(k string, n int) int {
	v, err := strconv.Atoi(os.Getenv(k))
	if err != nil {
		return n
	}
	return v
}
func envFloat(k string, n float64) float64 {
	v, err := strconv.ParseFloat(os.Getenv(k), 64)
	if err != nil {
		return n
	}
	return v
}
func configuration() (config, error) {
	c := config{identity: env("LOGOS_AGENT_IDENTITY_DIR", "/var/lib/logos-agent/identity"), artifacts: env("LOGOS_AGENT_ARTIFACT_ROOT", "/var/lib/logos-agent/artifacts"), state: env("LOGOS_AGENT_STATE_ROOT", "/var/lib/logos-agent/state"), workspace: env("LOGOS_AGENT_WORKSPACE_IMAGE", "ghcr.io/logososs/logos-agent-workspace:latest"), localNet: env("LOGOS_AGENT_SESSION_NETWORK", "logos-agent-net"), cloudNet: env("LOGOS_AGENT_REMOTE_NETWORK", "logos-agent-remote-net"), egressNet: env("LOGOS_AGENT_SESSION_EGRESS_NETWORK", "logos-agent-egress-net"), artVolume: env("LOGOS_AGENT_ARTIFACT_VOLUME", "logos_agent_artifacts"), stateVolume: env("LOGOS_AGENT_STATE_VOLUME", "logos_agent_state"), defaultMB: envInt("LOGOS_AGENT_SESSION_MEMORY_MB", 4096), budgetMB: envInt("LOGOS_AGENT_MEMORY_BUDGET_MB", 0), maxParallel: envInt("LOGOS_AGENT_MAX_PARALLEL_SESSIONS", 10), screenshotLimit: int64(envInt("LOGOS_AGENT_SCREENSHOT_MAX_BYTES", 25<<20)), hostShare: envFloat("LOGOS_AGENT_HOST_MEMORY_SHARE", 0.5), startLoad: envFloat("LOGOS_AGENT_START_BELOW_LOAD", 0.6), pauseLoad: envFloat("LOGOS_AGENT_PAUSE_ABOVE_LOAD", 0.85), scheduler: time.Duration(max(0.1, envFloat("LOGOS_AGENT_SCHEDULER_INTERVAL_S", 2)) * float64(time.Second))}
	if c.defaultMB <= 0 || c.maxParallel < 0 || c.pauseLoad <= c.startLoad {
		return c, errors.New("invalid worker resource settings")
	}
	return c, nil
}
func (c config) cloudRelay() bool {
	switch c.cloudNet {
	case "", "host", "bridge", "none", c.localNet, c.egressNet:
		return false
	}
	return true
}

type worker struct {
	cfg              config
	core             *coreClient
	engine           *engine
	sessions         *sessionManager
	hostMB, budgetMB int
	memoryMu         sync.Mutex
	memory           map[int64]int64
	memoryStamp      time.Time
	ready            atomic.Bool
	replies          sync.WaitGroup
}

func (w *worker) report(ctx context.Context, ready bool) ([]operatorCommand, error) {
	w.memoryMu.Lock()
	memory := w.memory
	if memory == nil || time.Since(w.memoryStamp) >= 10*time.Second {
		memory = map[int64]int64{}
	}
	w.memoryMu.Unlock()
	resources := record{"max_parallel": w.cfg.maxParallel, "session_memory_mb": w.cfg.defaultMB, "budget_mb": w.budgetMB, "host_mb": w.hostMB, "cloud_relay": w.cfg.cloudRelay(), "held_mb": w.sessions.held(), "memory": memory}
	var report struct {
		LastContact string            `json:"last_contact"`
		Commands    []operatorCommand `json:"commands"`
	}
	if err := w.core.call(ctx, "heartbeat", record{"ready": ready, "resources": resources}, &report); err != nil {
		return nil, err
	}
	if report.LastContact == "" {
		return nil, errors.New("Core returned an invalid heartbeat receipt")
	}
	return report.Commands, nil
}
func runEvery(ctx context.Context, d time.Duration, fn func(context.Context) error) {
	for ctx.Err() == nil {
		if err := fn(ctx); err != nil && ctx.Err() == nil {
			log.Print(err)
		}
		if wait(ctx, d) != nil {
			return
		}
	}
}
func (w *worker) heartbeat(ctx context.Context) error {
	ready := w.ready.Load() && w.engine.healthy(ctx, w.cfg.workspace)
	commands, err := w.report(ctx, ready)
	if err != nil {
		return err
	}
	if ready {
		f, err := os.OpenFile(healthFile, os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_ = f.Close()
		now := time.Now()
		if err = os.Chtimes(healthFile, now, now); err != nil {
			return err
		}
	} else {
		_ = os.Remove(healthFile)
	}
	for _, command := range commands {
		w.replies.Go(func() { w.reply(ctx, command) })
	}
	return nil
}
func (w *worker) cleanup(ctx context.Context) error {
	var rows []struct {
		ID       int64
		Checkout string `json:"volume_name"`
		Cache    string `json:"cache_name"`
	}
	if err := w.core.call(ctx, "volumes/pending", record{}, &rows); err != nil {
		return err
	}
	for _, r := range rows {
		if r.ID <= 0 || !strings.HasPrefix(r.Checkout, "logos_agent_ws_") || !strings.HasPrefix(r.Cache, "logos_agent_cache_") || strings.ContainsAny(r.Checkout+r.Cache, "/\\") {
			return errors.New("invalid managed volume cleanup request")
		}
		for _, name := range []string{r.Checkout, r.Cache} {
			err := w.engine.request(ctx, "DELETE", "/volumes/"+url.PathEscape(name)+"?force=false", nil, nil)
			if err != nil && !statusIs(err, 404) {
				return err
			}
		}
		if err := w.core.call(ctx, fmt.Sprintf("volumes/%d/removed", r.ID), record{}, nil); err != nil {
			return err
		}
	}
	return nil
}
func (w *worker) sampleMemory(ctx context.Context) error {
	stamp := time.Now()
	usage, err := w.engine.sample(ctx)
	if err == nil && len(usage) > 0 {
		err = w.core.store(ctx, "record_memory_peaks", record{"samples": usage}, true, nil)
	}
	w.memoryMu.Lock()
	defer w.memoryMu.Unlock()
	if err != nil {
		w.memory = nil
		return err
	}
	w.memory, w.memoryStamp = usage, stamp
	return nil
}
func (g *gitHub) verifyIdentity(ctx context.Context) error {
	tokens := []string{os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), os.Getenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN")}
	expected := env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, token := range tokens {
		if token == "" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := client.Do(req)
		if err != nil {
			log.Print("GitHub account could not be verified")
			continue
		}
		var acct struct{ Login string }
		err = json.NewDecoder(res.Body).Decode(&acct)
		_ = res.Body.Close()
		if res.StatusCode != 200 || err != nil || acct.Login == "" {
			log.Print("GitHub account unavailable")
			continue
		}
		if !strings.EqualFold(acct.Login, strings.TrimSpace(expected)) {
			return errors.New("configured GitHub token belongs to a different account")
		}
		g.verifiedLogin = acct.Login
	}
	return nil
}
func (w *worker) serve(ctx context.Context) error {
	_ = os.Remove(healthFile)
	if err := w.sessions.github.verifyIdentity(ctx); err != nil {
		return err
	}
	var info engineInfo
	if err := w.engine.request(ctx, "GET", "/info", nil, &info); err != nil {
		return err
	}
	w.hostMB = int(info.MemTotal >> 20)
	w.budgetMB = w.cfg.budgetMB
	if w.budgetMB <= 0 {
		w.budgetMB = int(float64(w.hostMB) * max(0, min(w.cfg.hostShare, 1)))
	}
	if w.hostMB <= 0 {
		return errors.New("the Docker engine did not provide a valid host memory budget")
	}
	for {
		if _, err := w.report(ctx, false); err == nil {
			break
		} else if ctx.Err() == nil {
			log.Printf("worker registration failed: %v", err)
		}
		if err := wait(ctx, 5*time.Second); err != nil {
			return err
		}
	}
	runtime, stop := context.WithCancel(ctx)
	var tasks sync.WaitGroup
	started := false
	defer func() {
		w.ready.Store(false)
		stop()
		tasks.Wait()
		w.replies.Wait()
		_ = os.Remove(healthFile)
		closing, done := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = w.report(closing, false)
		done()
		if started {
			w.sessions.stop()
		}
	}()
	if err := w.engine.bind(runtime, w.cfg.identity, info); err != nil {
		return err
	}
	if err := w.engine.network(runtime, w.cfg.localNet, true); err != nil {
		return err
	}
	if err := w.engine.network(runtime, w.cfg.egressNet, false); err != nil {
		return err
	}
	if _, err := w.engine.volume(runtime, w.cfg.artVolume, map[string]string{"logos.agent": "artifacts"}); err != nil {
		return err
	}
	if err := w.startGrantSocket(runtime, &tasks); err != nil {
		return err
	}
	if err := w.sessions.start(runtime); err != nil {
		return err
	}
	started = true
	w.ready.Store(true)
	tasks.Go(func() { runEvery(runtime, 5*time.Second, w.heartbeat) })
	tasks.Go(func() { runEvery(runtime, 30*time.Second, w.cleanup) })
	tasks.Go(func() { runEvery(runtime, 2*time.Second, w.sampleMemory) })
	<-runtime.Done()
	return nil
}
func run(ctx context.Context) error {
	cfg, err := configuration()
	if err != nil {
		return err
	}
	u, err := coreURL(os.Getenv("LOGOS_AGENT_CORE_URL"))
	if err != nil {
		return err
	}
	id, lock, err := acquireIdentity(cfg.identity, u.String(), os.Getenv("LOGOS_AGENT_WORKER_ID"))
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, expire := context.WithCancelCause(ctx)
	defer expire(nil)
	core, err := newCoreClient(u, id, func() {
		expire(errors.New("Core cannot confirm an expired write; restart to reconcile assigned sessions"))
	})
	if err != nil {
		return err
	}
	defer core.http.CloseIdleConnections()
	w := &worker{cfg: cfg, core: core, engine: newEngine(id.Installation)}
	defer w.engine.http.CloseIdleConnections()
	w.sessions = newSessionManager(w)
	err = w.serve(ctx)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}
func main() {
	if len(os.Args) > 1 && os.Args[1] == "--healthcheck" {
		s, err := os.Stat(healthFile)
		if err != nil || time.Since(s.ModTime()) < 0 || time.Since(s.ModTime()) >= 30*time.Second {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, "usage:", filepath.Base(os.Args[0]), "[--healthcheck]")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
