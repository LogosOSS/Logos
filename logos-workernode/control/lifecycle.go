package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
)

func durationEnv(name string, fallback time.Duration) time.Duration {
	n, err := strconv.ParseFloat(os.Getenv(name), 64)
	if err != nil || n <= 0 {
		return fallback
	}
	return time.Duration(n * float64(time.Second))
}
func readyTimeout() time.Duration {
	seconds, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("LOGOS_VLLM_READY_TIMEOUT_S")), 10, 32)
	if err != nil {
		return 15 * time.Minute
	}
	return time.Duration(max(60, seconds)) * time.Second
}

var errWakeOOM = errors.New("wake failed with CUDA OOM")

func wakeOutOfMemory(body io.Reader) bool {
	raw, _ := io.ReadAll(io.LimitReader(body, 64<<10))
	message := strings.ToLower(string(raw))
	return strings.Contains(message, "out of memory") &&
		(strings.Contains(message, "cuda") || strings.Contains(message, "cumem_allocator"))
}

func object(v any) map[string]any { m, _ := v.(map[string]any); return m }
func number(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case json.Number:
		n, _ := x.Float64()
		return n
	}
	return 0
}
func localGet(ctx context.Context, port int, method, endpoint string, timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, endpoint), nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && !(method == http.MethodPost && res.StatusCode == http.StatusAccepted) {
		if endpoint == "/wake_up" && wakeOutOfMemory(res.Body) {
			return nil, errWakeOOM
		}
		return nil, fmt.Errorf("vLLM %s returned HTTP %d", req.URL.Path, res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, 4<<20))
}
func verifyRustVersion(ctx context.Context, port int, expected string) error {
	raw, err := localGet(ctx, port, http.MethodGet, "/version", 5*time.Second)
	if err != nil {
		return fmt.Errorf("verify Rust lane identity: %w", err)
	}
	var info struct {
		Version string `json:"version"`
		Rust    string `json:"rust_frontend_version"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || expected == "" || expected == "unknown" || info.Version != expected || info.Rust != expected {
		return fmt.Errorf("vLLM /version did not confirm the Rust text API for installed vLLM %q", expected)
	}
	return nil
}

func (e *laneEngine) addEventLocked(l *managedLane, kind, note string) {
	e.events = append(e.events, map[string]any{"event_id": rand.Text(), "timestamp": time.Now().UTC(), "lane_id": l.config.LaneID(), "model": l.config.Model, "event": kind, "details": note, "port": l.port, "old_port": nil})
	if len(e.events) > 200 {
		e.events = slices.Clone(e.events[len(e.events)-200:])
	}
	e.changedLocked()
}
func (e *laneEngine) removeLocked(l *managedLane) {
	id := l.config.LaneID()
	if e.lanes[id] != l {
		return
	}
	delete(e.lanes, id)
	if i := slices.Index(e.order, id); i >= 0 {
		e.order = slices.Delete(e.order, i, i+1)
	}
	e.changedLocked()
}
func (e *laneEngine) reservePortLocked() (int, error) {
	for p := e.cfg.Worker.PortStart; p <= e.cfg.Worker.PortEnd; p++ {
		used := false
		for _, l := range e.lanes {
			if l.port == p {
				used = true
				break
			}
		}
		if used {
			continue
		}
		ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(p))
		if err == nil {
			ln.Close()
			return p, nil
		}
	}
	return 0, errors.New("no available lane port")
}
func (e *laneEngine) claimLocked(request laneStart, static bool, budget *budgetObservation, replacing *managedLane) (*managedLane, lane.Launch, error) {
	id := request.LaneID()
	if e.lanes[id] != replacing {
		return nil, lane.Launch{}, fmt.Errorf("lane %q already exists", id)
	}
	if limit := e.cfg.Worker.MaxLanes; replacing == nil && limit > 0 && len(e.lanes) >= limit {
		return nil, lane.Launch{}, fmt.Errorf("MAX_LANES limit reached (%d)", limit)
	}
	original := request.Config
	var overrides map[string]any
	if request.inherited != nil && !request.restore {
		original.Engine = *request.inherited
		overrides = e.cfg.Engines.VLLM.Overrides[original.Model]
	}
	// Compare a changed default's parallel layout before validating it against
	// the former GPU pin. A wider default must not prevent crash recovery.
	recovering := replacing != nil && replacing.transition == "recovering"
	if recovering {
		original.GPUs = ""
	}
	c, err := original.WithOverrides(overrides, e.cfg.Engines.VLLM.DisableSleep)
	if err != nil {
		return nil, lane.Launch{}, err
	}
	snap := e.gpu.Snapshot()
	if !snap.NvidiaAvailable {
		return nil, lane.Launch{}, errors.New("vLLM lanes require nvidia-smi for GPU accounting")
	}
	c = c.WithAutoTP(snap, e.profiles[c.Model])
	if recovering {
		c.GPUs = replacing.config.GPUs
		if parallelLayoutChanged(c, replacing.config) {
			c = replacing.config
			if e.cfg.Engines.VLLM.DisableSleep {
				c.Engine.Sleep = false
			}
		}
	}
	if c.RustText() && e.profiles[c.Model]["calibration_stale"] == true {
		return nil, lane.Launch{}, fmt.Errorf("Rust text model %q has a stale calibration; recalibrate before starting the lane", c.Model)
	}
	if _, err := e.modelSourceLocked(c.Model, c.Engine.Args); err != nil {
		return nil, lane.Launch{}, err
	}
	if err := compilerSetup(c, e.cfg.Worker.GPUs); err != nil {
		return nil, lane.Launch{}, err
	}
	blocked := e.blockedLocked(id, budget != nil)
	if budget != nil {
		snap = budget.devices
		for _, d := range snap.Devices {
			if budget.usage.Occupied[d.ID] {
				blocked = append(blocked, d.Extra.Index)
			}
		}
	}
	c, err = e.placeLocked(c, snap, replacing, blocked, budget != nil)
	if err != nil {
		return nil, lane.Launch{}, err
	}
	var port int
	if replacing != nil {
		port = replacing.port
	} else {
		port, err = e.reservePortLocked()
	}
	if err != nil {
		return nil, lane.Launch{}, err
	}
	launch, err := c.Launch(e.cfg, port, e.profiles[c.Model], snap.Total/float64(max(1, len(snap.Devices))), snap.CUDAArch(), "")
	if err != nil {
		return nil, lane.Launch{}, err
	}
	if err = e.allowedLocked(c, budget != nil); err != nil {
		return nil, lane.Launch{}, err
	}
	if budget != nil {
		if _, err = e.requireBudgetLocked(c, budget); err != nil {
			return nil, lane.Launch{}, err
		}
	}
	l := &managedLane{config: c, inherited: request.inherited, port: port, static: static, state: "starting", sleeping: "unsupported", done: make(chan struct{}), launch: time.Now()}
	l.calibrationID, _ = nodeInt(e.profiles[c.Model]["calibration_id"])
	l.engineSignature = engineSignature(e.cfg.Engines.VLLM)
	_, l.blockedFields = launchControls(append(slices.Clone(e.cfg.Engines.VLLM.Args), c.Engine.Args...))
	if e.ram != nil {
		if _, ok := e.ram.entries[c.Model]; ok {
			l.ramHome = e.ram.home
			launch.Env["HF_HOME"] = l.ramHome
			launch.Env["HF_HUB_CACHE"] = filepath.Join(l.ramHome, "hub")
		}
	}
	if c.Engine.Sleep {
		l.sleeping = "awake"
	}
	e.lanes[id] = l
	if replacing == nil {
		e.order = append(e.order, id)
	}
	e.changedLocked()
	return l, launch, nil
}
func (e *laneEngine) add(ctx context.Context, c lane.Config, static bool) (map[string]any, error) {
	return e.start(ctx, inheritedLane(c), static, nil)
}
func (e *laneEngine) start(ctx context.Context, c laneStart, static bool, budget *budgetObservation) (map[string]any, error) {
	return e.spawn(ctx, c, static, budget, true, true, nil)
}
func (e *laneEngine) spawn(ctx context.Context, c laneStart, static bool, budget *budgetObservation, tryShards, tryCache bool, replacing *managedLane) (map[string]any, error) {
	l, launch, err := e.claim(ctx, c, static, budget, replacing)
	if err != nil {
		return nil, err
	}
	abandon := func() {
		if replacing != nil && e.lanes[c.LaneID()] == l {
			e.lanes[c.LaneID()] = replacing
			e.changedLocked()
		} else {
			e.removeLocked(l)
		}
	}
	if budget == nil {
		_ = e.waitHeadroom(ctx, l.config)
	}
	cacheDir, meta := e.laneCache(l.config)
	_ = purgeArtifacts(ctx, staleLaneArtifacts(cacheDir, meta))
	var sharded string
	if tryShards {
		sharded, err = e.prepareShards(ctx, l.config, false)
		if err != nil && ctx.Err() == nil {
			log.Printf("Lane %q falls back to full checkpoint: %v", c.LaneID(), err)
		}
		if sharded != "" {
			launch.Args[2] = sharded
			launch.Args = slices.Insert(launch.Args, 3, "--load-format", "sharded_state", "--served-model-name", c.Model)
		}
	}
	if err := expandModelPath(ctx, l.config, &launch); err != nil {
		e.mu.Lock()
		abandon()
		close(l.done)
		e.mu.Unlock()
		return nil, err
	}
	var recent recentOutput
	cmd := exec.Command(launch.Args[0], launch.Args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout = io.MultiWriter(os.Stdout, &recent)
	cmd.Stderr = io.MultiWriter(os.Stderr, &recent)
	env := make([]string, 0, len(launch.Env))
	for k, v := range launch.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	e.mu.Lock()
	if ctx.Err() != nil {
		abandon()
		close(l.done)
		e.mu.Unlock()
		return nil, ctx.Err()
	}
	// A pending launch may outlive its approval while preparing the cache.
	if _, err = e.modelSourceLocked(l.config.Model, l.config.Engine.Args); err == nil {
		err = cmd.Start()
	}
	if err != nil {
		abandon()
		close(l.done)
		e.mu.Unlock()
		return nil, err
	}
	l.process = cmd
	l.logs = &recent
	e.mu.Unlock()
	go func() {
		waitErr := cmd.Wait()
		// TP ranks can outlive an exited engine leader while still holding GPUs.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		e.mu.Lock()
		defer e.mu.Unlock()
		code := cmd.ProcessState.ExitCode()
		l.exitCode = &code
		if l.transition != "stopping" && e.lanes[l.config.LaneID()] == l {
			l.state = "error"
			l.fatal = recent.fatalCUDA()
			e.rejectUnservedLocked(l, &recent)
			msg := "vLLM exited"
			if waitErr != nil {
				msg = waitErr.Error()
			}
			e.addEventLocked(l, "crashed", msg)
		}
		close(l.done)
	}()
	readiness, cancel := context.WithTimeout(ctx, readyTimeout())
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := localGet(readiness, l.port, http.MethodGet, "/health", 5*time.Second); err == nil {
			if l.config.RustText() {
				if err := verifyRustVersion(readiness, l.port, e.version); err != nil {
					e.stop(l)
					e.mu.Lock()
					abandon()
					e.mu.Unlock()
					return nil, err
				}
			}
			e.mu.Lock()
			if l.exitCode == nil && l.transition != "stopping" {
				l.state = "loaded"
				l.pids = device.ProcessTree(cmd.Process.Pid)
				l.launchControls, _ = launchControls(launch.Args)
				elapsed := time.Since(l.launch).Seconds()
				l.coldSeconds = &elapsed
				e.addEventLocked(l, "started", "")
				status := e.laneStatusLocked(l)
				e.mu.Unlock()
				writeCacheMeta(cacheDir, meta)
				e.gpu.Poll(ctx)
				return status, nil
			}
			e.mu.Unlock()
		}
		select {
		case <-l.done:
			e.mu.Lock()
			abandon()
			e.mu.Unlock()
			if sharded != "" && recent.shardFailure() && ctx.Err() == nil {
				e.rejectShards(sharded)
				return e.spawn(ctx, c, static, budget, false, tryCache, replacing)
			}
			if tryCache && recent.compileFailure() && e.recoverCompileCache(ctx, c.Model, cacheDir) {
				return e.spawn(ctx, c, static, budget, tryShards, false, replacing)
			}
			return nil, fmt.Errorf("vLLM for %s exited before becoming ready", c.Model)
		case <-readiness.Done():
			e.stop(l)
			e.mu.Lock()
			abandon()
			e.mu.Unlock()
			return nil, readiness.Err()
		case <-ticker.C:
		}
	}
}
func (e *laneEngine) stop(l *managedLane) error {
	e.mu.Lock()
	p := l.process
	done := l.done
	dead := l.exitCode != nil
	owned := maps.Clone(l.pids)
	e.mu.Unlock()
	if p == nil {
		return nil
	}
	if owned == nil {
		owned = map[int]bool{}
	}
	maps.Copy(owned, device.ProcessTree(p.Process.Pid))
	if !dead {
		_ = syscall.Kill(-p.Process.Pid, syscall.SIGTERM)
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			_ = syscall.Kill(-p.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	released := device.WaitReleased(ctx, owned, time.Second, device.ComputeProcesses)
	e.mu.Lock()
	l.stuckVRAM = !released
	if !released {
		l.state = "error"
		e.addEventLocked(l, "crash_restart_skipped_stuck_vram", "VRAM remains allocated after the vLLM process exited")
	}
	e.mu.Unlock()
	if !released {
		return errors.New("GPU memory remains allocated after stopping vLLM")
	}
	return nil
}
func (e *laneEngine) waitIdle(ctx context.Context, l *managedLane, limit time.Duration) error {
	until, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		e.mu.Lock()
		active := l.active
		changed := e.changed
		e.mu.Unlock()
		if active == 0 {
			return nil
		}
		select {
		case <-until.Done():
			return until.Err()
		case <-changed:
		}
	}
}
func (e *laneEngine) beginTransition(ctx context.Context, id, target, expected string) (*managedLane, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.lanes[id]
	if l == nil {
		if target == "stopping" && expected == "" {
			return nil, nil
		}
		return nil, fmt.Errorf("lane %q not found", id)
	}
	if expected != "" && expected != l.config.Model {
		return nil, laneMismatch("lane no longer serves the expected model")
	}
	if target == "stopping" && l.static {
		return nil, fmt.Errorf("cannot remove static or mismatched lane %q", id)
	}
	for {
		if e.lanes[id] != l || l.transition != "" || l.state == "starting" {
			return nil, fmt.Errorf("lane %q is busy", id)
		}
		if err := e.allowedLocked(l.config, expected != ""); err != nil {
			return nil, err
		}
		if target == "draining" || !e.peerChangingGPUsLocked(l) {
			break
		}
		if err := e.waitForChangeLocked(ctx); err != nil {
			return nil, err
		}
	}
	if target == "restarting" {
		target = "stopping"
	}
	l.transition = target
	e.changedLocked()
	return l, nil
}
func (e *laneEngine) endTransition(l *managedLane) {
	e.mu.Lock()
	l.transition = ""
	e.changedLocked()
	e.mu.Unlock()
}
func (e *laneEngine) remove(ctx context.Context, id, expected string) error {
	l, err := e.beginTransition(ctx, id, "stopping", expected)
	if err != nil || l == nil {
		return err
	}
	defer e.endTransition(l)
	if err = e.waitIdle(ctx, l, 2*time.Minute); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := e.stop(l); err != nil {
		return err
	}
	e.mu.Lock()
	e.addEventLocked(l, "removed", "")
	e.removeLocked(l)
	e.mu.Unlock()
	e.gpu.Poll(ctx)
	return nil
}
func (e *laneEngine) sleepWake(ctx context.Context, id string, wake bool, p map[string]any) (map[string]any, error) {
	transition := "draining"
	if wake {
		transition = "waking"
	}
	l, err := e.beginTransition(ctx, id, transition, "")
	if err != nil {
		return nil, err
	}
	defer e.endTransition(l)
	if !l.config.Engine.Sleep {
		return nil, fmt.Errorf("sleep mode is disabled on lane %q", id)
	}
	now := time.Now()
	endpoint, target, event := "/wake_up", "awake", "woke"
	if !wake {
		mode := cmp.Or(stringField(p, "mode"), "wait")
		if mode != "force" {
			if err = e.waitIdle(ctx, l, 2*time.Minute); err != nil {
				return nil, err
			}
		}
		level := int(number(p["level"]))
		if level == 0 {
			level = 1
		}
		endpoint = "/sleep?" + url.Values{"mode": []string{mode}, "level": []string{strconv.Itoa(level)}}.Encode()
		target, event = "sleeping", "slept"
		e.mu.Lock()
		l.transition = "falling_asleep"
		e.changedLocked()
		e.mu.Unlock()
	}
	if _, err := localGet(ctx, l.port, http.MethodPost, endpoint, 2*time.Minute); err != nil {
		if errors.Is(err, errWakeOOM) {
			return nil, e.discardFailedWake(ctx, l)
		}
		return nil, err
	}
	if wake && l.config.Engine.MMCache > 0 {
		_, _ = localGet(ctx, l.port, http.MethodPost, "/reset_mm_cache", 10*time.Second)
	}
	e.mu.Lock()
	l.sleepGeneration++
	// Only the cumulative process counters survive a residency change.
	// The next status sample measures memory and model state again.
	l.observation = laneObservation{counters: l.observation.counters}
	l.stuckSince = time.Time{}
	l.sleeping = target
	if wake {
		v := time.Since(now).Seconds()
		l.wakeSeconds = &v
	}
	l.transition = ""
	e.addEventLocked(l, event, "")
	st := e.laneStatusLocked(l)
	e.mu.Unlock()
	e.gpu.Poll(ctx)
	return st, nil
}

// Keep the GPU and port reserved until the child and its ranks have exited.
func (e *laneEngine) discardFailedWake(ctx context.Context, l *managedLane) error {
	e.mu.Lock()
	l.transition = "stopping"
	e.addEventLocked(l, "wake_oom", errWakeOOM.Error())
	e.mu.Unlock()
	if err := e.stop(l); err != nil {
		return fmt.Errorf("%w: %v", errWakeOOM, err)
	}
	e.gpu.Poll(ctx)
	e.mu.Lock()
	e.removeLocked(l)
	e.mu.Unlock()
	return errWakeOOM
}

func (e *laneEngine) Acquire(ctx context.Context, id string) (inferenceLane, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	l := e.lanes[id]
	if l == nil || l.state != "loaded" || l.transition != "" || l.sleeping == "sleeping" || l.exitCode != nil {
		return inferenceLane{}, fmt.Errorf("lane %q is not routable", id)
	}
	l.active++
	e.countRevision++
	e.broadcastLocked()
	return inferenceLane{release: func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.lanes[id] == l {
			e.releaseLocked(l)
		}
	}, RustText: l.config.RustText(), Port: l.port, InferenceEndpoint: "/v1/chat/completions", AllowedMediaDomains: slices.Clone(e.cfg.Engines.VLLM.Domains)}, nil
}
func (e *laneEngine) Release(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if l := e.lanes[id]; l != nil {
		e.releaseLocked(l)
	}
}
func (e *laneEngine) releaseLocked(l *managedLane) {
	l.active = max(0, l.active-1)
	e.countRevision++
	e.broadcastLocked()
}
func (e *laneEngine) Close() {
	e.closeCalibration()
	e.mu.Lock()
	var all []*managedLane
	for _, l := range e.lanes {
		l.transition = "stopping"
		all = append(all, l)
	}
	e.mu.Unlock()
	for _, l := range all {
		e.stop(l)
	}
}
func parallelLayoutChanged(a, b lane.Config) bool {
	before, errA := a.GPUCount(nil)
	after, errB := b.GPUCount(nil)
	return errA != nil || errB != nil || a.Engine.TP != b.Engine.TP || before != after
}

// A reload explicitly hands the lane back to node defaults. Resolve topology
// before taking down the old process and only commit inheritance on success.
func (e *laneEngine) reloadConfig(previous laneStart, static bool) (laneStart, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := previous.Config
	if previous.inherited != nil {
		c.Engine = *previous.inherited
	}
	c.AutoTP = true
	if !static {
		c.GPUs = ""
	}
	next := inheritedLane(c)
	desired, err := c.WithOverrides(e.cfg.Engines.VLLM.Overrides[c.Model], e.cfg.Engines.VLLM.DisableSleep)
	if err != nil {
		return laneStart{}, err
	}
	next.Config = desired.WithAutoTP(e.gpu.Snapshot(), e.profiles[c.Model])
	if !parallelLayoutChanged(previous.Config, next.Config) {
		next.GPUs = previous.GPUs
	}
	return next, nil
}

func (e *laneEngine) plannedRestart(previous laneStart, desired lane.Config, params map[string]any, static bool) (laneStart, error) {
	if !reflect.DeepEqual(desired, previous.Config) {
		return laneStart{Config: desired}, nil
	}
	if params["force_restart"] != true || params["from_node_config"] != true || params["nightly_gpu_budget"] == true {
		return previous, nil
	}
	next, err := e.reloadConfig(previous, static)
	if err == nil && parallelLayoutChanged(previous.Config, next.Config) {
		err = e.checkLayout(next.Config)
	}
	return next, err
}

func (e *laneEngine) reconfigure(ctx context.Context, id string, p map[string]any) (map[string]any, error) {
	e.mu.Lock()
	l := e.lanes[id]
	if l == nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("lane %q not found", id)
	}
	if l.transition != "" || l.state == "starting" {
		e.mu.Unlock()
		return nil, errors.New("a busy lane cannot be reconfigured")
	}
	old := l.config
	previous := l.restartConfig()
	active := l.active
	st := e.laneStatusLocked(l)
	e.mu.Unlock()
	updates := object(p["updates"])
	if len(updates) == 0 && p["force_restart"] != true {
		return st, nil
	}
	b, _ := json.Marshal(old)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	if opts := object(updates["vllm_config"]); opts != nil {
		maps.Copy(object(raw["vllm_config"]), opts)
	}
	for k, v := range updates {
		if _, known := raw[k]; known && k != "vllm_config" && v != nil {
			raw[k] = v
		}
	}
	// A dynamic lane's placement was computed for its previous layout.
	// Validate a new layout against an explicit update or the worker pool.
	// Static lanes retain their configured devices across topology changes.
	reusePin := !l.static && updates["gpu_devices"] == nil
	if reusePin {
		raw["gpu_devices"] = ""
	}
	desired, err := lane.Decode(raw)
	if err != nil {
		return nil, err
	}
	if parallelLayoutChanged(old, desired) {
		desired.AutoTP = false
		if desired.GPUs == "" {
			if err := e.checkLayout(desired); err != nil {
				return nil, err
			}
		}
	} else if reusePin {
		desired.GPUs = old.GPUs
	}
	if desired.LaneID() != id {
		return nil, errors.New("reconfiguration changed lane identity")
	}
	if p["force_restart"] != true && !needsRestart(old, desired) && (p["require_idle"] != true || reflect.DeepEqual(old.Engine, desired.Engine)) {
		return st, nil
	}
	if active != 0 && (p["require_idle"] == true || p["force_restart"] == true) {
		return nil, errors.New("a busy lane cannot be reconfigured")
	}
	next, err := e.plannedRestart(previous, desired, p, l.static)
	if err != nil {
		return nil, err
	}
	var minimum map[int]float64
	nightly, _ := p["nightly_gpu_budget"].(bool)
	if nightly {
		minimum, err = e.existingBudget(ctx, id, &desired)
		if err != nil {
			return nil, err
		}
	} else {
		e.mu.Lock()
		err = e.allowedLocked(old, false)
		e.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	st, err = e.replaceLane(ctx, previous, next, nightly, minimum)
	if err == nil && p["force_restart"] == true {
		st["restarted"] = true
	}
	return st, err
}

var errRestoreFailed = errors.New("restore failed")

// Keep the lane ID, port and capacity slot reserved during a planned restart.
// An unsuccessful launch restores the previous settings and static flag.
func (e *laneEngine) replaceLane(ctx context.Context, previous, next laneStart, nightly bool, minimum map[int]float64) (map[string]any, error) {
	id := previous.LaneID()
	l, err := e.beginTransition(ctx, id, "restarting", previous.Model)
	if err != nil {
		return nil, err
	}
	defer e.endTransition(l)
	if err = e.waitIdle(ctx, l, 2*time.Minute); err != nil {
		return nil, err
	}
	if err = e.stop(l); err != nil {
		return nil, err
	}
	e.gpu.Poll(ctx)
	start := func(request laneStart) (map[string]any, error) {
		var budget *budgetObservation
		if nightly {
			observation, err := e.observeBudget(ctx, 0, minimum)
			if err != nil {
				return nil, err
			}
			budget = observation
		}
		return e.spawn(ctx, request, l.static, budget, true, true, l)
	}
	status, err := start(next)
	if err == nil {
		return status, nil
	}
	previous.restore = true
	if _, restoreErr := start(previous); restoreErr != nil {
		// The previous handle still holds the slot for the recovery loop.
		e.mu.Lock()
		l.state = "error"
		e.mu.Unlock()
		return nil, fmt.Errorf("reconfiguration failed: %v; %w: %w", err, errRestoreFailed, restoreErr)
	}
	return nil, err
}

// Check the allowed devices before stopping the current process. The claim
// after shutdown still checks current occupancy, reservations and free VRAM.
func (e *laneEngine) checkLayout(c lane.Config) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	n, err := c.GPUCount(e.cfg.Engines.VLLM.Args)
	if err != nil {
		return err
	}
	snap := e.gpu.Snapshot()
	blocked := e.blockedLocked(c.LaneID(), false)
	var usable []int
	for _, d := range snap.Devices {
		i := d.Extra.Index
		if d.Health != "faulted" && !slices.Contains(snap.Faulted, i) && !slices.Contains(blocked, i) {
			usable = append(usable, i)
		}
	}
	allowed := lane.Indices(e.cfg.Worker.GPUs, usable)
	if modelPool, _ := e.cfg.Logos.Overrides[c.Model]["gpu_devices"].(string); modelPool != "" {
		allowed = lane.Indices(modelPool, allowed)
	}
	if c.GPUs != "" {
		allowed = lane.Indices(c.GPUs, allowed)
	}
	if len(usable) == 0 || len(allowed) < n {
		return errors.New("too few usable GPUs for parallel layout")
	}
	return nil
}
