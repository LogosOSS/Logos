package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type replayProfile struct {
	MaxSequences int        `json:"max_sequences"`
	Serial       bool       `json:"serial_prefill"`
	KV           int        `json:"kv_tokens"`
	Prefill      float64    `json:"prefill_tokens_s"`
	Decode       [4]float64 `json:"decode_s"`
	Context      int
	TP           int     `json:"tensor_parallel_size"`
	Loaded       float64 `json:"loaded_vram_mb"`
	Residual     float64 `json:"sleeping_residual_mb"`
	Cold         float64 `json:"cold_load_time_s"`
	Unload       float64 `json:"unload_time_s"`
	Wake         float64 `json:"wake_from_sleep_time_s"`
	Budget       float64 `json:"kv_budget_mb"`
}

type replayRequest struct {
	WorkerFeedback bool `json:"worker_feedback,omitempty"`
	// Potential service times never enter the scheduler. Only the engine
	// chooses a value, at the instant a new prefix can actually start.
	Potential     []float64 `json:"potential,omitempty"`
	Group         int       `json:"group,omitempty"`
	ServiceActual float64   `json:"service_actual,omitempty"`

	ServiceFirst   float64  `json:"service_first_s,omitempty"`
	FirstFix       *float64 `json:"first_s"`
	Served         *float64 `json:"served_s"`
	ServedFirst    *float64 `json:"served_first_s"`
	ServedShadow   *float64 `json:"served_shadow_s"`
	Index          int      `json:"index"`
	Model          string   `json:"model"`
	Prompt         int      `json:"prompt_tokens"`
	Output         int      `json:"output_tokens"`
	Limit          bool     `json:"context_limit"`
	Arrival        float64  `json:"arrival_s"`
	OK             bool     `json:"ok"`
	First          *float64 `json:"ttft_s"`
	Last           float64  `json:"ttlt_s"`
	Shadow         *float64 `json:"shadow_s"`
	Estimate       *float64 `json:"estimate_s"`
	Tier           string   `json:"tier"`
	Rerouted       bool     `json:"rerouted"`
	Queue          float64  `json:"queue_s"`
	Depth          int      `json:"depth"`
	PredictedQueue float64  `json:"predicted_queue_s"`
}

type replayPlacement struct {
	Model, Devices string
	Awake          bool
}

type replayInput struct {
	WorkerFeedback bool `json:"worker_feedback,omitempty"`

	Policy    string
	NoSleep   bool    `json:"no_sleep"`
	GPUs      int     `json:"gpus_per_worker"`
	GPUMemory float64 `json:"gpu_memory_mb"`
	Models    map[string]*replayProfile
	Initial   [][]replayPlacement
	Patterns  [][]replayRequest
}

type replayLane struct {
	replayPlacement
	*replayEngine
}

type replayNode struct {
	feedback  bool
	updates   laneUpdates
	mu        sync.Mutex
	t         *testing.T
	r         *Registry
	s         *session
	noSleep   bool
	gpus      int
	gpuMemory float64
	profiles  map[string]*replayProfile
	lanes     map[string]*replayLane
	pending   bool
	actions   map[string]int
	byModel   map[string]map[string]int
}

const replayGPU = 49152

func (n *replayNode) install(id string, p replayPlacement) {
	if n.lanes[id] != nil {
		panic("replay replaced a lane without releasing it")
	}
	n.lanes[id] = &replayLane{replayPlacement: p, replayEngine: &replayEngine{profile: n.profiles[p.Model], lock: n.mu.Lock, unlock: n.mu.Unlock}}
}

// Report only work already visible to the simulated engine. The scheduler
// never sees a requested job's eventual output length or completion time.
func (n *replayNode) report() {
	rows := []any{}
	free := make([]float64, n.gpus)
	for d := range free {
		free[d] = n.gpuMemory
	}
	for _, id := range slices.Sorted(maps.Keys(n.lanes)) {
		l := n.lanes[id]
		l.advance()
		p := l.profile
		running, waiting := l.counts()
		state, sleep, resident := "sleeping", "sleeping", p.Residual
		if l.Awake {
			state, sleep, resident = "loaded", "awake", p.Loaded
			if running > 0 {
				state = "running"
			}
		}
		if n.noSleep {
			sleep = "unsupported"
		}
		devices := strings.Split(l.Devices, ",")
		if len(devices) != p.TP {
			panic("invalid replay tensor parallel placement")
		}
		seen := 0
		for _, device := range devices {
			d, err := strconv.Atoi(device)
			if err != nil || d < 0 || d >= len(free) || seen&(1<<d) != 0 {
				panic("invalid replay placement")
			}
			seen |= 1 << d
			// Check every device again when an add or wake becomes visible.
			free[d] -= resident / float64(p.TP)
			if free[d] < 0 {
				panic("replay VRAM overcommit")
			}
		}
		// Worker status exposes the E2E histogram. The registry learns
		// from completions below. Do not inject a separate lane p50.
		parallel := max(1, p.KV/p.Context)
		if p.MaxSequences > 0 {
			parallel = min(parallel, p.MaxSequences)
		}
		rows = append(rows, map[string]any{
			"model": l.Model, "lane_id": id, "gpu_devices": l.Devices, "effective_vram_mb": resident, "runtime_state": state, "sleep_state": sleep, "sleep_mode_enabled": !n.noSleep,
			"num_parallel": parallel, "context_length": p.Context, "active_requests": running + waiting,
			"lane_config":     map[string]any{"model": l.Model, "vllm": true, "gpu_devices": l.Devices},
			"backend_metrics": map[string]any{"requests_running": running, "queue_waiting": waiting, "gpu_cache_usage_percent": 100 * l.usage() / float64(p.KV)},
		})
	}
	devices := []any{}
	var available float64
	for d, mb := range free {
		available += mb
		devices = append(devices, map[string]any{"health": "ok", "memory_total_mb": n.gpuMemory, "memory_free_mb": mb, "extra": map[string]int{"index": d}})
	}
	profiles := map[string]coldProfile{}
	for model, p := range n.profiles {
		profiles[model] = coldProfile{Engine: "vllm", Source: "calibrated", Base: p.Loaded, Loaded: p.Loaded, Residual: p.Residual, ColdSeconds: p.Cold, WakeSeconds: p.Wake, TP: p.TP, KV: p.Budget, GMU: p.Loaded / (n.gpuMemory * float64(p.TP)), MaxContext: p.Context, Pairs: []coldKV{{MB: p.Budget, Context: p.Context}}}
	}
	// Simple measures pressure only across distinct, fresh worker reports.
	rt := coldRuntime(n.t, map[string]any{
		"timestamp": time.Now(), "lanes": rows, "gpu_devices": "all", "model_profiles": profiles, "max_lanes": 8,
		"devices": map[string]any{"mode": "nvidia", "devices": devices, "telemetry_available": true, "free_memory_mb": available},
	})
	if n.feedback {
		n.updates = laneUpdates{enabled: true, base: rt}
	}
	if err := n.r.receive(n.s, Frame{Type: "status", Runtime: rt}); err != nil {
		n.t.Error(err)
	}
}

func (n *replayNode) changed(req *replayRequest) {
	if n.pending {
		return
	}
	n.pending = true
	delay := 100 * time.Millisecond
	if n.feedback {
		delay = replayFeedback(req.Index)
	}
	time.AfterFunc(delay, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.pending = false
		if n.s.life.Err() != nil {
			return
		}
		if n.feedback {
			n.reportCounts()
		} else {
			n.report()
		}
	})
}

// Mirror the EWMA in latency_observations without a database. We observe
// completed work, with no samples carried across seeds or policy runs.
func (n *replayNode) learn(model, metric string, seconds float64) {
	if seconds <= 0 {
		return
	}
	n.r.mu.Lock()
	defer n.r.mu.Unlock()
	key := latencyKey{model, n.s.Provider, metric}
	v := n.r.latency[key]
	if v.count == 0 {
		v.seconds = seconds
	} else {
		v.seconds = .8*v.seconds + .2*seconds
	}
	v.count++
	n.r.latency[key] = v
}

func (n *replayNode) commands(peer *websocket.Conn) {
	for {
		var c struct {
			ID     string `json:"cmd_id"`
			Action string
			Params map[string]any
		}
		if err := wsjson.Read(n.s.life, peer, &c); err != nil {
			if n.s.life.Err() == nil {
				n.t.Error(err)
			}
			return
		}
		id := c.Params["lane_id"].(string)
		n.mu.Lock()
		l := n.lanes[id]
		delay := 1.
		if n.noSleep && c.Action != "add_lane" && c.Action != "delete_lane" {
			panic("unsupported replay command " + c.Action)
		}
		switch c.Action {
		case "add_lane":
			delay = n.profiles[c.Params["model"].(string)].Cold
		case "wake_lane":
			delay = l.profile.Wake
		case "delete_lane":
			if n.noSleep {
				if a, b := l.counts(); a+b > 0 {
					panic("started unloading a busy lane")
				}
				delay = l.profile.Unload
			}
		case "sleep_lane":
		default:
			panic("unexpected command " + c.Action)
		}
		n.mu.Unlock()
		select {
		case <-n.s.life.Done():
			// A planner-initiated sleep can outlive the last response.
			return
		case <-time.After(replayTime(delay)):
		}
		n.mu.Lock()
		n.actions[c.Action]++
		if c.Action == "add_lane" {
			n.byModel[c.Params["model"].(string)][c.Action]++
		} else {
			n.byModel[l.Model][c.Action]++
		}
		switch c.Action {
		case "add_lane":
			n.install(id, replayPlacement{c.Params["model"].(string), c.Params["gpu_devices"].(string), true})
			n.learn(n.lanes[id].Model, "cold", delay)
		case "wake_lane":
			l.Awake = true
			n.learn(l.Model, "sleeping", delay)
		default:
			if a, b := l.counts(); a+b > 0 {
				panic("busy eviction")
			}
			if c.Action == "delete_lane" {
				delete(n.lanes, id)
			} else {
				l.Awake = false
			}
		}
		if err := n.r.receive(n.s, Frame{Type: "command_result", ID: c.ID, Success: true}); err != nil {
			n.t.Error(err)
		}
		n.report()
		n.mu.Unlock()
	}
}

func replayTime(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func (n *replayNode) serve(ctx context.Context, lease *WarmLease, req *replayRequest, start time.Time) {
	j := &replayJob{request: req, prompt: req.Prompt, output: req.Output, serviceFirst: req.ServiceFirst, done: make(chan struct{})}
	n.mu.Lock()
	l := n.lanes[lease.Lane]
	if l == nil || !l.Awake || l.Model != req.Model {
		panic("lease has no serving lane")
	}
	l.add(j)
	n.changed(req)
	n.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-j.done:
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	req.Last = time.Since(start).Seconds()
	if !j.first.IsZero() && !j.first.After(time.Now()) {
		v := j.first.Sub(start).Seconds()
		req.First = &v
	}
	select {
	case <-j.done:
		req.OK = !req.Limit
		elapsed := req.Last - req.Queue
		if req.First == nil {
			panic("completed without content")
		}
		n.learn(req.Model, "e2e", elapsed)
		if req.Output > 1 {
			// The worker removes one decode step from the prefill
			// observation. The registry adds that intercept back once.
			step := (req.Last - *req.First) / float64(req.Output-1)
			n.learn(req.Model, "ttft", step)
			n.learn(req.Model, "prefill_per_token", (*req.First-req.Queue-step)/float64(req.Prompt))
		}
	default:
		l.remove(j)
	}
	n.changed(req)
}

// Both alternatives see the same pre-admission state and never route work.
// The first fix shares the new warm formula and the baseline reclaim cost.
func replayForecast(r *Registry, id int64, model string, prompt int) (Readiness, float64, float64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	depth := r.providerQueueDepth(id, model)
	e, ok := r.estimateWithDepth(id, model, prompt, depth)
	if ok && e.Reclaim > 0 {
		// The stall floor applies after placement and victim selection.
		// Recompute the same plan to recover its unadjusted cost.
		plan := r.reclaim(r.sessions[id], model, time.Now(), true)
		original := e.Seconds - e.Reclaim + plan.reclaimSeconds
		return e, original, original, true
	}
	if !ok || e.Tier != "warm" {
		return e, e.Seconds, e.Seconds, ok
	}
	s := r.sessions[id]
	var old laneLoad
	for _, l := range s.warm.lanes {
		if !r.canUseWarmLane(s, l, model, nil) {
			continue
		}
		old.parallel += l.parallel
		old.running += l.engineRunning
		old.waiting += l.waiting
		old.accepted += max(l.running, float64(s.warm.active[l.id]))
		old.service = max(old.service, l.service)
	}
	queue := old.wait(depth, r.latency[latencyKey{model, id, "e2e"}].seconds)
	return e, queue + e.Learned + e.Prefill, e.Seconds, true
}

func replayOne(ctx context.Context, r *Registry, nodes map[int64]*replayNode, providers []int64, req *replayRequest) {
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	r.RecordDemand(req.Model, false)
	start := time.Now()
	estimates := make(map[int64]Readiness)
	shadows := make(map[int64]float64)
	firstFix := make(map[int64]float64)
	for _, id := range providers {
		if e, prev, first, ok := replayForecast(r, id, req.Model, req.Prompt); ok {
			shadows[id] = prev
			firstFix[id] = first
			estimates[id] = e
		}
	}
	_, req.Depth = r.QueueDepth(req.Model)
	lease, err := r.AcquireQueued(ctx, providers, req.Model, req.Prompt+23000, QueuePriority{Value: 5}, PeerRouting{QueueEstimates: estimates, PromptTokens: req.Prompt})
	req.Queue = time.Since(start).Seconds()
	if err != nil {
		if err != context.DeadlineExceeded {
			panic(err)
		}
		req.Last = req.Queue
		return
	}
	defer lease.Release()
	id := lease.PredictedProvider
	if id == 0 {
		id = lease.Provider
	}
	req.Rerouted = id != lease.Provider
	if e, ok := estimates[id]; ok {
		prev, first := shadows[id], firstFix[id]
		req.Shadow, req.FirstFix = &prev, &first
		req.Tier = e.Tier
		req.Estimate = &e.Seconds
		req.PredictedQueue = e.Queue
	}
	// Retrospective grouping only. All three values were computed before
	// queueing, even when another worker ended up serving the request.
	if e, ok := estimates[lease.Provider]; ok {
		prev, first := shadows[lease.Provider], firstFix[lease.Provider]
		req.Served, req.ServedFirst, req.ServedShadow = &e.Seconds, &first, &prev
	}
	nodes[lease.Provider].serve(ctx, lease, req, start)
}

func replayRun(t *testing.T, input *replayInput) map[string]int {
	gpus := input.GPUs
	if gpus == 0 {
		gpus = 2
	}
	memory := input.GPUMemory
	if memory == 0 {
		memory = replayGPU
	}
	if (gpus != 1 && gpus != 2) || memory <= 0 {
		t.Fatal("expected one or two GPUs with positive replay capacity")
	}
	if input.NoSleep {
		for _, p := range input.Models {
			if p == nil || p.Cold <= 0 || p.Unload <= 0 || p.Context <= 0 || p.KV <= 0 || p.Budget <= 0 || p.Loaded <= 0 || p.TP < 1 || p.TP > gpus || p.MaxSequences < 0 {
				t.Fatal("invalid replay load, unload, context or capacity profile")
			}
		}
		for _, pattern := range input.Patterns {
			for _, req := range pattern {
				p := input.Models[req.Model]
				if p == nil || req.Prompt < 1 || req.Output < 1 || req.Output > min(p.Context, p.KV)-req.Prompt {
					t.Fatal("replay job exceeds its model's usable context")
				}
			}
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	r := NewRegistry(24 * time.Hour)
	r.StreamTimeout = 600 * time.Second // Standard Compose budget for a busy drain.
	r.latency = map[latencyKey]latencyValue{}
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	simple, ettft := r.AutomaticRouting()
	if r.planner.mode != input.Policy || simple != (input.Policy == "simple") || simple == ettft || r.coldDisabled || r.coldApply {
		t.Fatal("unexpected scheduler configuration")
	}
	providers := []int64{}
	nodes := map[int64]*replayNode{}
	defer stop()
	for i, initial := range input.Initial {
		id := int64(i + 1)
		providers = append(providers, id)
		s, err := r.attach(ctx, nil, Admission{Provider: id, Worker: fmt.Sprintf("sim-%d", id), Capabilities: slices.Sorted(maps.Keys(input.Models))})
		if err != nil {
			t.Fatal(err)
		}
		s.actions = map[string]bool{"add_lane": true, "delete_lane": true}
		if !input.NoSleep {
			s.actions["wake_lane"], s.actions["sleep_lane"] = true, true
		}
		handshake := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
		peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: handshake}})
		if err != nil {
			t.Fatal(err)
		}
		defer s.conn.CloseNow()
		defer peer.CloseNow()
		n := &replayNode{t: t, r: r, s: s, profiles: input.Models, noSleep: input.NoSleep, gpus: gpus, gpuMemory: memory, lanes: map[string]*replayLane{}, actions: map[string]int{}}
		n.byModel = make(map[string]map[string]int)
		for model := range input.Models {
			n.byModel[model] = make(map[string]int)
		}
		for k, p := range initial {
			if input.NoSleep && !p.Awake {
				continue
			}
			n.install(fmt.Sprintf("warm-%d", k), p)
		}
		nodes[id] = n
		n.feedback = input.WorkerFeedback
		n.report()
		if n.feedback {
			go n.periodicReport(ctx)
		}
		go n.commands(peer)
		go r.residencyLoop(s)
	}
	synctest.Wait()
	for i, pattern := range input.Patterns {
		if i > 0 {
			time.Sleep(90 * time.Second)
		}
		start := time.Now()
		var wg sync.WaitGroup
		for j := range pattern {
			req := &pattern[j]
			req.WorkerFeedback = input.WorkerFeedback
			time.Sleep(time.Until(start.Add(replayTime(req.Arrival))))
			wg.Go(func() { replayOne(ctx, r, nodes, providers, req) })
			synctest.Wait()
		}
		wg.Wait()
		t.Logf("pattern %d, %d requests, %.2fs virtual", i, len(pattern), time.Since(start).Seconds())
	}
	stop()
	synctest.Wait()
	actions := map[string]int{}
	for _, id := range providers {
		t.Logf("node %d %v", id, nodes[id].actions)
		for i, model := range slices.Sorted(maps.Keys(input.Models)) {
			t.Logf("commands %d M%d %v", id, i+1, nodes[id].byModel[model])
		}
		for action, count := range nodes[id].actions {
			actions[action] += count
		}
	}
	return actions
}

// TestPaperReplay runs only with a local synthetic workload. The registry,
// scheduler and planner execute unchanged, including worker command messages.
func TestPaperReplay(t *testing.T) {
	base := os.Getenv("LOGOS_REPLAY_PATH")
	if base == "" {
		t.Skip("set LOGOS_REPLAY_PATH to a prepared replay file stem")
	}
	data, err := os.ReadFile(base + ".in.json")
	if err != nil {
		t.Fatal(err)
	}
	var input replayInput
	if err = json.Unmarshal(data, &input); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOGOS_RESIDENCY_POLICY", input.Policy)
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	if input.WorkerFeedback {
		t.Setenv("LOGOS_IDLE_SLEEP_L1_S", "1800")
	} else {
		t.Setenv("LOGOS_IDLE_SLEEP_L1_S", "60")
	}
	for _, batch := range input.Patterns {
		for _, req := range batch {
			if len(req.Potential) != 0 && (len(req.Potential) != 4 || slices.ContainsFunc(req.Potential, func(v float64) bool { return v <= 0 })) {
				t.Fatal("expected four positive service times per request")
			}
		}
	}
	synctest.Test(t, func(t *testing.T) { replayRun(t, &input) })
	data, err = json.Marshal(input.Patterns)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(base+".out.json", data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReplayCountsContentAndContextExhaustion(t *testing.T) {
	for _, policy := range []string{"demand", "simple"} {
		t.Run(policy, func(t *testing.T) {
			t.Setenv("LOGOS_RESIDENCY_POLICY", policy)
			t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
			p := &replayProfile{TP: 1, Loaded: 1024, KV: 200, Context: 100, Prefill: 20, Decode: [4]float64{.25, .25, .25, .25}}
			input := replayInput{Policy: policy, Models: map[string]*replayProfile{"m": p}, Initial: [][]replayPlacement{{{"m", "0", true}}}, Patterns: [][]replayRequest{{
				{Model: "m", Prompt: 10, Output: 4}, {Model: "m", Index: 1, Prompt: 10, Output: 90, Limit: true, Arrival: 4},
			}}}
			synctest.Test(t, func(t *testing.T) { replayRun(t, &input) })
			a, b := input.Patterns[0][0], input.Patterns[0][1]
			if !a.OK || b.OK || a.First == nil || *a.First != .5 || a.Last != 1.25 || b.First == nil || *b.First != .5 || b.Last != 22.75 {
				t.Fatalf("invalid replay outcomes: %+v %+v", a, b)
			}
			if a.Estimate == nil || *a.Estimate != 0 || b.Estimate == nil || *b.Estimate != .5 || b.Shadow == nil || *b.Shadow != *b.Estimate {
				t.Fatal("forecast did not use only earlier completions")
			}
		})
	}
}

func TestReplayStatusUsesCurrentVirtualTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewRegistry(time.Minute)
		s, err := r.attach(ctx, nil, Admission{Provider: 1, Worker: "sim"})
		if err != nil {
			t.Fatal(err)
		}
		n := replayNode{t: t, r: r, s: s, gpus: 1, gpuMemory: replayGPU}
		for range 2 {
			n.report()
			if !engineTime(s, time.Now()).Equal(time.Now()) {
				t.Fatal("missing or stale measurement timestamp")
			}
			time.Sleep(time.Second)
		}
	})
}
