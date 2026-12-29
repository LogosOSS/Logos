// Package worker manages the authenticated connection from each GPU provider.
package worker

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"logos.local/orchestrator/profiles"
)

var ErrOffline = errors.New("No active logosnode worker session")
var ErrStale = errors.New("Worker session is stale")
var ErrReplaced = errors.New("Worker session replaced")

type Admission struct {
	Provider                 int64
	Worker                   string
	Capabilities, Configured []string
}

type ticket struct {
	Admission
	expires time.Time
}

type Snapshot struct {
	Provider     int64                      `json:"provider_id"`
	ID           string                     `json:"session_id"`
	Worker       string                     `json:"worker_id"`
	Capabilities []string                   `json:"capabilities_models"`
	Configured   []string                   `json:"configured_models"`
	HasStatus    bool                       `json:"first_status_received"`
	Heartbeat    time.Time                  `json:"last_heartbeat"`
	Runtime      map[string]json.RawMessage `json:"runtime"`
	Events       []json.RawMessage          `json:"events"`
}

type Registry struct {
	AnnounceRemoteCode           func(context.Context, int64, string, int64) bool
	ResolveRemoteCode            func(context.Context, int64, string)
	remoteNotices                map[coldKey]*remoteNotice
	modelUpdates                 sync.RWMutex
	MLXWorkerKey                 func(context.Context, int64) (string, error)
	pressure                     map[string]*pressureWindow
	latencyDB                    *sql.DB
	latency                      map[latencyKey]latencyValue
	metrics                      *SchedulerMetrics
	CalibrationDB                *sql.DB
	journalHolds                 map[int64]JournalHold
	manualLoads                  map[manualLoadKey]*manualLoad
	calibrationTickMu            sync.Mutex
	calibrationWindow            calibrationWindow
	unloadStamp                  int64
	planner                      residencyPolicy
	demand                       map[string]*modelDemand
	demandEpoch                  time.Time
	demandPending                bool
	prefix                       prefixCache
	hints                        map[string]warmHint
	tracked                      map[string]*ScheduledRequest
	ColdGuards                   ColdGuardStore
	coldDisabled, coldApply      bool
	coldLoadDelay, coldWakeDelay time.Duration
	coldCooldown                 map[coldKey]time.Time
	maintenance                  *maintenanceLeases
	warmChanged                  chan struct{}
	reconnect                    reconnectWindow
	warmQueue                    map[string][]*warmWaiter
	warmRound                    map[string]int
	Profiles                     liveProfileStore
	Config                       NodeConfigStore
	Settings                     NodeSettingsStore
	ShareProfiles                bool
	profileLocks                 [32]sync.Mutex
	Capabilities                 CapabilityStore
	Platforms                    PlatformStore
	shareKick                    chan struct{}
	shareQueue                   shareQueue
	shareApply                   sync.Mutex // one decision at a time about who takes a configuration: giving, removing, updating
	shareFailed                  shareFailures
	ProbeLogs                    ProbeWriter
	StreamLimits                 StreamLimits
	StreamTimeout                time.Duration
	syncLocks                    [32]sync.Mutex
	mu                           sync.Mutex
	tickets                      map[string]ticket
	sessions                     map[int64]*session
	stale                        time.Duration
}

type session struct {
	deletedModels        map[string]bool
	extraWindow          *pressureWindow
	laneHistory          map[laneProcess]laneHistory
	residencyMetricModel string
	lastModelSwitch      time.Time
	lastSample           time.Time
	lastSampleStamp      string
	benchmark            *BenchmarkReservation
	bookedModels         map[string]int
	metricsText          string
	restoreWake          chan struct{}
	restorePending       bool
	restorePins          map[string]map[string]restorePin
	demandWake           chan struct{}
	restoreRetry         map[string]time.Time
	lockUpdates          map[string]lockRevision
	extra                *coldProposal
	residency            residencyState
	cold                 *coldProposal
	manualPending        map[string]*coldProposal
	coldCache            coldCache
	failedLoads          map[string]string
	warm                 warmState
	profileStatus        chan Frame
	actions              map[string]bool
	refresh              nodeRefresh
	profileDigest        [32]byte
	calibration          calibrationProgress
	catalogSynced        bool
	platform             string // the platform this session stored last
	connected            time.Time
	calibrating          bool
	Snapshot
	canCancel bool
	conn      *websocket.Conn
	writing   chan struct{}
	life      context.Context
	cancel    context.CancelCauseFunc
	stoppedAt atomic.Pointer[time.Time]
	pending   map[string]pendingCommand
	streams   map[string]*commandStream
	buffered  int
	statuses  int
}

type Frame struct {
	LifecycleRevision *int64 `json:"lifecycle_revision,omitempty"`
	statusesBefore    int
	rejected          bool
	MetricsText       json.RawMessage `json:"metrics_text"`
	ContentType       string          `json:"content_type"`
	profiles.Report
	KeyReport        *profiles.Report           `json:"key_report,omitempty"`
	Replay           bool                       `json:"replay"`
	CalibratingModel string                     `json:"calibrating_model"`
	PendingSnapshots []string                   `json:"pending_snapshots"`
	Calibrating      *bool                      `json:"calibrating"`
	Chunk            string                     `json:"chunk_b64"`
	StatusCode       int                        `json:"status_code"`
	Body             json.RawMessage            `json:"body"`
	Actions          []string                   `json:"actions"`
	Type             string                     `json:"type"`
	ID               string                     `json:"cmd_id"`
	Worker           string                     `json:"worker_id"`
	Capabilities     []string                   `json:"capabilities_models"`
	Configured       []string                   `json:"configured_models"`
	Runtime          map[string]json.RawMessage `json:"runtime"`
	LaneCounts       map[string]*int            `json:"counts,omitempty"`
	Event            json.RawMessage            `json:"event"`
	Result           json.RawMessage            `json:"result"`
	Success          bool                       `json:"success"`
	Error            string                     `json:"error"`
	Reason           string                     `json:"reason_code"`
	Errors           []string                   `json:"errors"`
}

func NewRegistry(stale time.Duration) *Registry {
	r := &Registry{StreamTimeout: 120 * time.Second, StreamLimits: DefaultStreamLimits(), tickets: make(map[string]ticket), sessions: make(map[int64]*session), stale: stale}
	r.shareKick = make(chan struct{}, 1)
	r.configureCold()
	r.planner = newResidencyPolicy()
	now := time.Now()
	r.reconnect.started = now
	r.demandEpoch = now
	r.prefix.disabled = prefixDisabled()
	return r
}

func randomID() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func modelNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) != "" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (r *Registry) conflict(a Admission, now time.Time) error {
	s := r.sessions[a.Provider]
	if s != nil && s.Worker != a.Worker && now.Sub(s.Heartbeat) <= r.stale {
		return fmt.Errorf("Worker '%s' is already connected. Stop the existing worker first.", s.Worker)
	}
	return nil
}

// Issue binds a short-lived single-use ticket to a verified provider key.
func (r *Registry) Issue(a Admission) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for token, t := range r.tickets {
		if !t.expires.After(now) {
			delete(r.tickets, token)
		}
	}
	if err := r.conflict(a, now); err != nil {
		return "", err
	}
	a.Capabilities = modelNames(a.Capabilities)
	a.Configured = modelNames(a.Configured)
	if len(a.Configured) == 0 {
		a.Configured = a.Capabilities
	}
	token := randomID()
	r.tickets[token] = ticket{a, now.Add(time.Minute)}
	return token, nil
}

func (r *Registry) Consume(token string) (Admission, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tickets[token]
	delete(r.tickets, token)
	return t.Admission, ok && t.expires.After(time.Now())
}

func (r *Registry) attach(ctx context.Context, conn *websocket.Conn, a Admission) (*session, error) {
	life, stop := context.WithCancelCause(ctx)
	now := time.Now().UTC()
	s := &session{restoreWake: make(chan struct{}, 1), profileStatus: make(chan Frame, 1), refresh: nodeRefresh{pending: map[string]bool{}, signal: make(chan struct{}, 1)}, connected: now, Snapshot: Snapshot{Provider: a.Provider, ID: randomID(), Worker: a.Worker, Capabilities: a.Capabilities, Configured: a.Configured,
		Heartbeat: now, Runtime: map[string]json.RawMessage{}, Events: []json.RawMessage{}}, conn: conn, writing: make(chan struct{}, 1), life: life, cancel: stop, pending: map[string]pendingCommand{}, streams: map[string]*commandStream{}}
	r.mu.Lock()
	if err := r.conflict(a, now); err != nil {
		r.mu.Unlock()
		stop(err)
		return nil, err
	}
	s.demandWake = make(chan struct{}, 1)
	_, s.restorePending = r.ColdGuards.(restoreStore)
	old := r.sessions[a.Provider]
	r.sessions[a.Provider] = s
	r.wakeScheduler()
	r.mu.Unlock()
	if old != nil {
		old.stop(ErrReplaced)
		old.conn.CloseNow()
	}
	return s, nil
}

// A consumer may be blocked on an HTTP write when the socket closes.
// Keep the first loss time even if detach follows a replacement or error.
func (s *session) stop(cause error) {
	at := time.Now()
	s.stoppedAt.CompareAndSwap(nil, &at)
	s.cancel(cause)
}

func (r *Registry) detach(s *session) {
	r.mu.Lock()
	r.disconnectLocked(s)
	r.mu.Unlock()
	s.stop(ErrOffline)
	s.conn.CloseNow()
}

func (r *Registry) Snapshot(id int64) (Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, err := r.active(id)
	if err != nil {
		return Snapshot{}, err
	}
	// All fields are replaced on receipt. Copy the event slice, whose backing
	// array is bounded and may be reused when the history is full.
	snap := s.Snapshot
	snap.Events = slices.Clone(s.Events)
	return snap, nil
}

func (r *Registry) active(id int64) (*session, error) {
	s := r.sessions[id]
	if s == nil {
		return nil, ErrOffline
	}
	if time.Since(s.Heartbeat) > r.stale {
		return nil, ErrStale
	}
	return s, nil
}

// Serve reads frames from one connection. A replaced connection cannot mutate
// the current session or deliver a previous owner's command results.
func (r *Registry) Serve(ctx context.Context, conn *websocket.Conn, a Admission) error {
	s, err := r.attach(ctx, conn, a)
	if err != nil {
		conn.Close(websocket.StatusPolicyViolation, "Conflicting worker session")
		return err
	}
	var mlxDone <-chan struct{}
	defer func() {
		r.detach(s)
		if mlxDone != nil {
			<-mlxDone
		}
	}()
	if r.ColdGuards != nil && !r.coldDisabled {
		go r.residencyLoop(s)
	}
	if r.Profiles != nil {
		go r.pushUpdates(s)
		go r.storeUpdates(s)
	}
	r.persistCapabilities(s)
	conn.SetReadLimit(256 << 20)
	updates := laneUpdates{enabled: conn.Subprotocol() == laneCountsProtocol}
	for {
		_, data, err := conn.Read(s.life)
		if err != nil {
			return err
		}
		var frame Frame
		if err = json.Unmarshal(data, &frame); err != nil {
			return err
		}
		if err := updates.expand(&frame); err != nil {
			return err
		}
		if err := r.receive(s, frame); err != nil {
			s.stop(err)
			return err
		}
		if frame.Type == "hello" && mlxDone == nil && slices.Contains(frame.Actions, mlxAction) {
			mlxDone = r.startMLXRelay(s)
		}
		if frame.Type == "event" && r.ProbeLogs != nil {
			if err := captureProbe(s.life, r.ProbeLogs, s.Provider, frame.Event); err != nil && s.life.Err() == nil {
				log.Printf("record calibration probe for provider %d: %v", s.Provider, err)
			}
		}
		if frame.Type == "hello" || frame.Type == "status" {
			r.persistCapabilities(s)
			r.persistPlatform(s)
			if frame.Type == "hello" || len(frame.Report.Keys) > 0 {
				r.requestAutoShare(s.Provider)
			}
			if frame.Type == "status" && r.Profiles != nil {
				r.enqueueStatus(s, frame)
			} else if err := r.syncReported(s, frame); err != nil && s.life.Err() == nil {
				log.Printf("persist profiles for provider %d: %v", s.Provider, err)
			}
		}
	}
}

func (r *Registry) receive(s *session, f Frame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.Provider] != s {
		return nil
	}
	switch f.Type {
	case "hello", "status":
		if f.Calibrating != nil && (*f.Calibrating || !time.Now().Before(s.calibration.optimisticUntil)) {
			s.calibrating = *f.Calibrating
			s.calibration.optimisticUntil = time.Time{}
		}
		if f.Type == "hello" && strings.TrimSpace(f.Worker) != "" {
			s.Worker = strings.TrimSpace(f.Worker)
		}
		if f.Type == "hello" {
			r.wakeScheduler()
			if f.Actions != nil {
				s.actions = helloActions(f.Actions)
				s.canCancel = s.actions["cancel_command"]
			}
			s.calibration.model = f.CalibratingModel
			for _, name := range f.PendingSnapshots {
				if name != "" {
					if s.calibration.pending == nil {
						s.calibration.pending = map[string]time.Time{}
					}
					s.calibration.pending[name] = time.Now().Add(time.Minute)
				}
			}
		}
		if f.Capabilities != nil {
			names := s.filterDeleted(modelNames(f.Capabilities))
			if !slices.Equal(s.Capabilities, names) {
				s.catalogSynced = false
				// A hello may change eligibility without advancing statuses.
				s.coldCache = coldCache{}
				s.Capabilities = names
			}
		}
		if f.Configured != nil {
			s.Configured = s.filterDeleted(modelNames(f.Configured))
		}
		if f.Type == "status" {
			s.Runtime = f.Runtime
			if s.Runtime == nil {
				s.Runtime = map[string]json.RawMessage{}
			}
			if !s.HasStatus && s.restorePending {
				s.requestRestore()
			}
			s.HasStatus = true
			s.statuses++
			now := time.Now()
			if s.observeStatus(f.LaneCounts, now) {
				r.hintIdleCapacity(s)
			}
			r.reconcileLoadFailures(s, now)
			for model := range r.hints {
				r.considerHintLocked(model)
			}
			r.wakeScheduler()
		}
	case "vllm_metrics":
		// Other frame types continue to work after malformed or oversized telemetry.
		if len(f.MetricsText) > 0 && f.MetricsText[0] == '"' && len(f.MetricsText) <= 6*(4<<20)+2 {
			var snapshot string
			if json.Unmarshal(f.MetricsText, &snapshot) == nil && len(snapshot) <= 4<<20 {
				s.metricsText = snapshot
			}
		}
	case "heartbeat":
	case "stream_start":
		if q := s.streams[f.ID]; q != nil && !q.started && !q.ended {
			q.started = true
			q.status = f.StatusCode
			q.media = f.ContentType
		}
	case "event":
		if len(f.Event) > 0 && f.Event[0] == '{' {
			if !f.Replay {
				s.noteCalibration(f.Event)
			}
			const maxEvents = 500
			if len(s.Events) == maxEvents {
				s.Events = append(s.Events[:0], s.Events[1:]...)
			}
			s.Events = append(s.Events, f.Event)
		}
	case "stream_chunk", "stream_end":
		if stream := s.streams[f.ID]; stream != nil && !stream.ended {
			if err := r.enqueue(s, stream, f); err != nil {
				return err
			}
		}
	case "command_result":
		if call, ok := s.pending[f.ID]; ok {
			delete(s.pending, f.ID)
			// Older workers have no lifecycle revision. Count statuses when the answer arrives,
			// even if the command goroutine is not scheduled again until after the next status.
			f.statusesBefore = s.statuses
			call.deliver(f)
		}
	default:
		return nil
	}
	s.Heartbeat = time.Now().UTC()
	return nil
}

// Cancel queued commands before dispatch. Once a frame starts, only session
// shutdown or a stalled write may interrupt it. Canceling a websocket.Write
// closes the connection for every other command sharing this session.
func (s *session) writeCommand(ctx context.Context, data []byte) error {
	return s.writeObserved(ctx, data, nil)
}

func (s *session) writeObserved(ctx context.Context, data []byte, beforeWrite func() error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.life.Done():
		return context.Cause(s.life)
	case s.writing <- struct{}{}:
	}
	defer func() { <-s.writing }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := context.Cause(s.life); err != nil {
		return err
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return err
		}
	}
	writeCtx, cancel := context.WithTimeout(s.life, 30*time.Second)
	defer cancel()
	return s.conn.Write(writeCtx, websocket.MessageText, data)
}

// Command waits for the response associated with this command on this session.
// Disconnect and replacement release all callers immediately.
func (r *Registry) Command(ctx context.Context, provider int64, action string, params map[string]any) (Frame, error) {
	return r.command(ctx, provider, action, params, nil)
}

func (r *Registry) command(ctx context.Context, provider int64, action string, params map[string]any, expected *session) (Frame, error) {
	return r.commandGuarded(ctx, provider, action, params, expected, nil)
}

func (r *Registry) commandGuarded(ctx context.Context, provider int64, action string, params map[string]any, expected *session, allow func() bool) (Frame, error) {
	if action == "start_calibration_session" || action == "stop_calibration_session" {
		return r.calibrationCommand(ctx, provider, action, params, expected, allow, false, 0)
	}
	return r.commandObserved(ctx, provider, action, params, expected, allow, nil)
}

func (r *Registry) commandObserved(ctx context.Context, provider int64, action string, params map[string]any, expected *session, allow func() bool, sent func()) (Frame, error) {
	return r.issueCommand(ctx, ctx, provider, action, params, expected, commandHooks{allow: allow, sent: sent})
}

type commandHooks struct {
	allow       func() bool
	beforeWrite func() error
	sent        func()
}

// A queued command belongs to its caller. An unload that has started
// writing still needs the worker's answer after the caller times out.
func (r *Registry) issueCommand(sendCtx, ctx context.Context, provider int64, action string, params map[string]any, expected *session, hooks commandHooks) (Frame, error) {
	id := randomID()
	if params == nil {
		params = map[string]any{}
	}
	data, err := json.Marshal(map[string]any{"type": "command", "cmd_id": id, "action": action, "params": params})
	if err != nil {
		return Frame{}, err
	}
	r.mu.Lock()
	s, err := r.active(provider)
	if err != nil {
		r.mu.Unlock()
		return Frame{}, err
	}
	if expected != nil && s != expected {
		r.mu.Unlock()
		return Frame{}, ErrOffline
	}
	if s.wouldLoadDeletedModel(action, params) || hooks.allow != nil && !hooks.allow() {
		r.mu.Unlock()
		return Frame{}, errColdSuperseded
	}
	var optimistic, oldDeadline time.Time
	oldCalibrating := s.calibrating
	if action == "start_calibration_session" {
		if r.cordonedLocked(provider) {
			r.mu.Unlock()
			return Frame{Success: false, Error: "Worker is cordoned for deployment"}, nil
		}
		oldDeadline = s.calibration.optimisticUntil
		optimistic = time.Now().Add(time.Minute)
		s.calibration.optimisticUntil = optimistic
		s.calibrating = true
		r.wakeScheduler()
	}
	undoStart := func() {
		if optimistic.IsZero() {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.calibration.optimisticUntil == optimistic {
			s.calibrating = oldCalibrating
			s.calibration.optimisticUntil = oldDeadline
			r.wakeScheduler()
		}
	}
	call := newPendingCommand(ctx, action)
	s.pending[id] = call
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(s.pending, id); r.mu.Unlock() }()
	if err := s.writeObserved(sendCtx, data, hooks.beforeWrite); err != nil {
		undoStart()
		return Frame{}, err
	}
	if hooks.sent != nil {
		hooks.sent()
	}
	frame, err := s.awaitCommandResult(ctx, call)
	if err != nil {
		if ctx.Err() != nil && s.life.Err() == nil && action != "cancel_command" {
			// Cancellation belongs to the original connection, never a replacement.
			r.mu.Lock()
			canCancel := s.canCancel
			r.mu.Unlock()
			if canCancel {
				go r.cancelCommand(s, id)
			}
		}
		return Frame{}, err
	}
	frame.checkCommandResult(action)
	if !frame.Success {
		undoStart()
	}
	return frame, nil
}

type pendingCommand struct {
	reply     chan Frame
	inference *inferenceReceipt
}

type inferenceReceipt struct {
	owner      context.Context
	started    atomic.Bool
	publishing sync.WaitGroup
}

func newPendingCommand(ctx context.Context, action string) pendingCommand {
	p := pendingCommand{reply: make(chan Frame, 1)}
	if action == "infer" {
		p.inference = &inferenceReceipt{owner: ctx}
	}
	return p
}

// A completed inference carries usage. Decide at receipt whether its
// owner was still waiting, independently of when the caller resumes.
func (p pendingCommand) deliver(frame Frame) {
	if receipt := p.inference; receipt != nil {
		// Register the handoff before a canceled caller can start waiting for it.
		receipt.publishing.Add(1)
		defer receipt.publishing.Done()
		receipt.started.Store(true)
		ctx := receipt.owner
		deadline, limited := ctx.Deadline()
		if limited && !time.Now().Before(deadline) || ctx.Err() != nil {
			return
		}
	}
	p.reply <- frame
}

func (s *session) awaitCommandResult(ctx context.Context, call pendingCommand) (Frame, error) {
	var stopped error
	select {
	case frame := <-call.reply:
		return frame, nil
	case <-s.life.Done():
		stopped = context.Cause(s.life)
	case <-ctx.Done():
		if call.inference == nil {
			return Frame{}, ctx.Err()
		}
		stopped = ctx.Err()
	}
	// A reply may be between checking the owner and publishing its usage.
	// Wait only for this local handoff, never for a worker to respond.
	if receipt := call.inference; receipt != nil && receipt.started.Load() {
		receipt.publishing.Wait()
	}
	select {
	case frame := <-call.reply:
		return frame, nil
	default:
		return Frame{}, stopped
	}
}

// The outer success flag acknowledges delivery. A rejected lane replacement
// reports its own outcome alongside the resulting lanes and rollback details.
func (f *Frame) checkCommandResult(action string) {
	if !f.Success || len(f.Result) == 0 {
		return
	}
	var result struct {
		OK      *bool    `json:"ok"`
		Success *bool    `json:"success"`
		Error   string   `json:"error"`
		Errors  []string `json:"errors"`
		Reason  string   `json:"reason_code"`
	}
	if json.Unmarshal(f.Result, &result) != nil {
		return
	}
	applyFailed := action == "apply_lanes" && result.Success != nil && !*result.Success
	if !applyFailed && (result.OK == nil || *result.OK) {
		return
	}
	f.rejected = true
	f.Success, f.Error, f.Errors, f.Reason = false, result.Error, result.Errors, result.Reason
	if applyFailed && f.Error == "" {
		f.Error = strings.Join(f.Errors, "; ")
	}
	if f.Error == "" {
		f.Error = "worker refused '" + action + "'"
	}
}

func (r *Registry) cancelCommand(s *session, id string) {
	// A busy writer must not discard the abort before the worker sees it.
	// The session bounds the write. Only the acknowledgement gets a timer.
	ctx, done := context.WithCancel(s.life)
	defer done()
	var timer *time.Timer
	sent := func() { timer = time.AfterFunc(10*time.Second, done) }
	reply, err := r.commandObserved(ctx, s.Provider, "cancel_command", map[string]any{"target_cmd_id": id}, s, nil, sent)
	if timer != nil {
		timer.Stop()
	}
	if r.metrics != nil {
		outcome := "failed"
		var result struct {
			Cancelled *bool `json:"cancelled"`
		}
		if err == nil && reply.Success && json.Unmarshal(reply.Result, &result) == nil && result.Cancelled != nil {
			outcome = "already_done"
			if *result.Cancelled {
				outcome = "aborted"
			}
		}
		r.metrics.cancellation.WithLabelValues(outcome).Inc()
	}
}
