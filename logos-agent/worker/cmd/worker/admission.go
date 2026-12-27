package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"logos.local/agent/capacity"
)

type modelLane struct {
	canonical   string
	deployments map[capacity.Deployment]bool
}

type policy struct {
	allowed     bool
	key         string
	all         map[capacity.Deployment]bool
	names       map[string]*modelLane
	defaultName string
}

func (s *sessionManager) policy(ctx context.Context) (policy, error) {
	p := policy{names: map[string]*modelLane{}, all: map[capacity.Deployment]bool{}}
	var key *int64
	if err := s.w.core.store(ctx, "agent_key_id", record{}, false, &key); err != nil || key == nil {
		return p, err
	}
	p.key = fmt.Sprint(*key)
	var rows []record
	if err := s.w.core.store(ctx, "reachable_deployments", record{}, false, &rows); err != nil {
		return p, err
	}
	primary := map[string]string{}
	for _, r := range rows {
		name := strings.TrimSpace(stringAt(r, "model_name"))
		if name == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(stringAt(r, "provider_type"))) {
		case "node", "node_controller", "ollama", "logos_worker_node", "logos-workernode", "logosnode":
		default:
			return p, nil
		}
		canonical := strings.ToLower(name)
		if primary[canonical] == "" {
			primary[canonical] = name
		}
		pair := capacity.Deployment{Provider: fmt.Sprint(r["provider_id"]), Model: fmt.Sprint(r["model_id"])}
		if r["provider_id"] == nil || r["model_id"] == nil {
			continue
		}
		p.all[pair] = true
		for _, alias := range append([]string{name}, strings.Split(stringAt(r, "aliases"), ",")...) {
			v := strings.ToLower(strings.TrimSpace(alias))
			if v == "" {
				continue
			}
			if p.names[v] == nil {
				p.names[v] = &modelLane{canonical: canonical, deployments: map[capacity.Deployment]bool{}}
			}
			p.names[v].deployments[pair] = true
		}
	}
	p.allowed = len(primary) > 0
	if v := strings.TrimSpace(os.Getenv("LOGOS_AGENT_DEFAULT_MODEL")); v != "" {
		if p.names[strings.ToLower(v)] != nil {
			p.defaultName = v
		}
	} else if p.names["local-most-powerful"] != nil {
		p.defaultName = "local-most-powerful"
	} else if len(primary) == 1 {
		for _, name := range primary {
			p.defaultName = name
		}
	}
	return p, nil
}

// Continue to check running sessions when permission lookup fails. An empty
// local lane makes the capacity pass yield work and prevents a new admission.
func (s *sessionManager) schedulingPolicy(ctx context.Context) policy {
	p, err := s.policy(ctx)
	if err != nil {
		log.Printf("cannot refresh local agent model permissions: %v", err)
	}
	return p
}

func (p policy) resolve(row record) string {
	if name := strings.TrimSpace(stringAt(row, "model")); name != "" {
		return name
	}
	return p.defaultName
}
func (p policy) lane(model string) map[capacity.Deployment]bool {
	// No partial catalog is usable when the local-only check fails.
	if !p.allowed {
		return map[capacity.Deployment]bool{}
	}
	if model == "" {
		return p.all
	}
	if rows := p.names[strings.ToLower(strings.TrimSpace(model))]; rows != nil {
		return rows.deployments
	}
	return map[capacity.Deployment]bool{}
}
func remote(row record) bool {
	return row["inference_provider_id"] != nil || row["inference_model_id"] != nil
}
func hasLocal(rows []record) bool {
	for _, row := range rows {
		if !remote(row) {
			return true
		}
	}
	return false
}
func (s *sessionManager) reading(ctx context.Context, p policy, lanes map[capacity.Deployment]bool, running []record, discount bool) capacity.Reading {
	ours := map[string]int{}
	for _, r := range running {
		if remote(r) {
			continue
		}
		// Legacy snapshots without per-key figures report the served name.
		name := strings.ToLower(p.resolve(r))
		if lane := p.names[name]; lane != nil {
			name = lane.canonical
		}
		if name != "" {
			ours[name]++
		}
	}
	opts := capacity.Options{Lane: lanes, OwnKey: p.key, OwnSessions: ours, DiscountOwn: discount, MaxAge: time.Duration(envFloat("LOGOS_AGENT_CAPACITY_STALE_AFTER_S", 30) * float64(time.Second))}
	timeout := time.Duration(envFloat("LOGOS_AGENT_CAPACITY_TIMEOUT_S", 1) * float64(time.Second))
	reading, timedOut := s.snapshot(ctx, opts, timeout)
	if timedOut && ctx.Err() == nil && discount && len(ours) > 0 {
		// Only a fresh live observation may avert a pause after a timeout.
		retry, _ := s.snapshot(ctx, opts, min(timeout, 500*time.Millisecond))
		if retry.OK && retry.Dynamic {
			return retry
		}
	}
	return reading
}

func (s *sessionManager) snapshot(ctx context.Context, opts capacity.Options, timeout time.Duration) (capacity.Reading, bool) {
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	var data json.RawMessage
	if err := s.w.core.call(ctx, "capacity/snapshot", record{}, &data); err != nil {
		var status *httpStatus
		timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &status) && status.kind == "capacity-timeout")
		return capacity.Unknown("worker capacity snapshot unavailable"), timedOut
	}
	r, err := capacity.Parse(data, opts)
	if err != nil {
		return capacity.Unknown("invalid worker capacity snapshot"), false
	}
	return r, false
}
func (s *sessionManager) available(r capacity.Reading, spent bool) bool {
	if !r.Dynamic {
		return true
	}
	changed := false
	for _, m := range r.Samples {
		if s.spent[m[0]] != m {
			changed = true
		}
		if spent {
			s.spent[m[0]] = m
		}
	}
	return changed
}
func (s *sessionManager) observe(r capacity.Reading) {
	s.capacityMu.Lock()
	defer s.capacityMu.Unlock()
	saturated, _ := r.Pause(s.w.cfg.pauseLoad)
	if !r.OK || !r.Reclaimable || saturated {
		s.quiet = time.Time{}
		s.quietSamples = nil
	} else if r.Dynamic && s.quiet.IsZero() {
		s.quiet = time.Now()
		s.quietSamples = map[string]capacity.Marker{}
		for _, m := range r.Observations {
			s.quietSamples[m[0]] = m
		}
	}
}
func (s *sessionManager) stable(r capacity.Reading) bool {
	s.capacityMu.Lock()
	defer s.capacityMu.Unlock()
	if !r.Dynamic {
		return true
	}
	if s.quiet.IsZero() || time.Since(s.quiet) < time.Duration(envFloat("LOGOS_AGENT_CAPACITY_RESUME_QUIET_S", 10)*float64(time.Second)) {
		return false
	}
	for _, m := range r.Samples {
		if s.quietSamples[m[0]] != m {
			return true
		}
	}
	return false
}
func (s *sessionManager) parallel(control, row record) (int, int) {
	mb := int(idAt(row, "memory_override_mb"))
	// A custom limit shares the budget with sessions of other sizes.
	// The claim checks their actual reservations in the same transaction.
	ceiling := s.w.budgetMB / capacity.MinSessionMB
	if mb <= 0 {
		mb = int(idAt(control, "session_memory_mb"))
		if mb <= 0 {
			mb = s.w.cfg.defaultMB
		}
		ceiling = s.w.budgetMB / mb
	}
	if control["max_parallel"] != nil {
		ceiling = min(ceiling, int(idAt(control, "max_parallel")))
	}
	return ceiling, mb
}
func (s *sessionManager) capacityFor(ctx context.Context, p policy, running, paused []record) capacity.Reading {
	// The scheduler needs a baseline for each paused model, even while
	// work on another model continues. The watcher supplies only active
	// sessions when there is local work to yield.
	var lanes map[capacity.Deployment]bool
	for _, group := range [][]record{running, paused} {
		for _, row := range group {
			if remote(row) {
				continue
			}
			if lanes == nil {
				lanes = map[capacity.Deployment]bool{}
			}
			maps.Copy(lanes, p.lane(p.resolve(row)))
		}
	}
	if lanes == nil {
		lanes = p.lane("")
	}
	return s.reading(ctx, p, lanes, running, true)
}

func (s *sessionManager) freezeRunning(ctx context.Context, running []record, operator bool, reason string) error {
	for _, row := range running {
		if !operator && remote(row) {
			continue
		}
		if err := s.freeze(ctx, row, reason); err != nil {
			return err
		}
	}
	return nil
}

// Pressure monitoring stays responsive while the admission pass waits for a slot
// or a store write. Freeze rechecks ownership/state under the shared yield lock.
func (s *sessionManager) watchCapacity(ctx context.Context) error {
	p := s.schedulingPolicy(ctx)
	var control record
	if err := s.w.core.store(ctx, "get_controls", record{}, false, &control); err != nil {
		return err
	}
	running, err := s.rows(ctx, "running")
	if err != nil {
		return err
	}
	if len(running) > 0 && stringAt(control, "mode") == "paused" {
		return s.freezeRunning(ctx, running, true, "the runner is paused")
	}
	var paused []record
	if !hasLocal(running) {
		paused, err = s.rows(ctx, "paused")
		if err != nil {
			return err
		}
	}
	reading := s.capacityFor(ctx, p, running, paused)
	s.observe(reading)
	pressure, why := reading.Pause(s.w.cfg.pauseLoad)
	if pressure {
		return s.freezeRunning(ctx, running, false, why)
	}
	return nil
}

func (s *sessionManager) schedule(ctx context.Context) error {
	s.admission.Lock()
	defer s.admission.Unlock()
	var control record
	if err := s.w.core.store(ctx, "get_controls", record{}, false, &control); err != nil {
		return err
	}
	running, err := s.rows(ctx, "running")
	if err != nil {
		return err
	}
	paused, err := s.rows(ctx, "paused")
	if err != nil {
		return err
	}
	for _, rows := range [][]record{running, paused} {
		if err = s.honorCancel(ctx, rows); err != nil {
			return err
		}
	}
	for _, status := range []string{"starting", "finalizing"} {
		rows, err := s.rows(ctx, status)
		if err != nil {
			return err
		}
		if err = s.honorCancel(ctx, rows); err != nil {
			return err
		}
	}
	mode := stringAt(control, "mode")
	if mode == "paused" && len(running) > 0 {
		return s.freezeRunning(ctx, running, true, "the runner is paused")
	}
	p := s.schedulingPolicy(ctx)
	reading := s.capacityFor(ctx, p, running, paused)
	s.observe(reading)
	pressure, reason := reading.Pause(s.w.cfg.pauseLoad)
	// With no local work to yield or resume, only the candidate's lane
	// decides admission. Other models need not have engine telemetry.
	pendingLocal := hasLocal(paused)
	pressure = pressure && (hasLocal(running) || pendingLocal)
	if mode == "paused" {
		return nil
	}
	if pressure {
		if err := s.freezeRunning(ctx, running, false, reason); err != nil {
			return err
		}
	}
	var resumeErr error
	for _, row := range paused {
		ceiling, _ := s.parallel(control, row)
		if len(running) >= ceiling {
			continue
		}
		why := "remote inference does not occupy local GPUs"
		var target capacity.Reading
		if !remote(row) {
			if !p.allowed || pressure {
				continue
			}
			target = s.reading(ctx, p, p.lane(p.resolve(row)), running, true)
			ok, reason := target.Resume(s.w.cfg.startLoad)
			if !ok || !s.stable(target) || !s.available(target, false) {
				continue
			}
			why = reason
		}
		ok, err := s.resume(ctx, row, why)
		if err != nil {
			resumeErr = errors.Join(resumeErr, err)
			if !s.stillPaused(ctx, row) {
				return resumeErr
			}
			continue
		}
		if ok {
			s.available(target, true)
			return resumeErr
		}
	}
	blockLocal := pressure || !p.allowed || (reading.Dynamic && pendingLocal)
	return errors.Join(resumeErr, s.admitQueued(ctx, control, p, running, paused, blockLocal))
}

// Continue after a failed resume only if both Core and Docker still agree
// on the same paused container. A lost reply can hide a successful thaw.
func (s *sessionManager) stillPaused(ctx context.Context, row record) bool {
	if ctx.Err() != nil {
		return false
	}
	id, cid := idAt(row, "id"), stringAt(row, "container_id")
	current, err := s.get(ctx, id)
	if err != nil || stringAt(current, "status") != "paused" || stringAt(current, "container_id") != cid {
		return false
	}
	container, ok, err := s.owned(ctx, id, cid)
	return err == nil && ok && container.State == "paused"
}

func (s *sessionManager) admitQueued(ctx context.Context, control record, p policy, running, paused []record, blockLocal bool) error {
	if stringAt(control, "mode") == "draining" {
		return nil
	}
	var waitingRemote bool
	if err := s.w.core.store(ctx, "has_waiting_remote_sessions", record{}, false, &waitingRemote); err != nil {
		return err
	}
	if waitingRemote && s.w.cfg.cloudRelay() {
		if took, err := s.claim(ctx, control, p, running, paused, true); err != nil || took {
			return err
		}
	}
	// A new local claim must not bypass the quiet period of a paused session.
	if blockLocal {
		return nil
	}
	_, err := s.claim(ctx, control, p, running, paused, false)
	return err
}
func (s *sessionManager) claim(ctx context.Context, control record, p policy, running, paused []record, cloud bool) (bool, error) {
	var candidate record
	args := record{"repository_jobs_only": true}
	if cloud {
		args["remote"] = true
	}
	if err := s.w.core.store(ctx, "next_queued_session", args, false, &candidate); err != nil || candidate == nil {
		return false, err
	}
	if remote(candidate) != cloud {
		return false, nil
	}
	ceiling, mb := s.parallel(control, candidate)
	if mb <= 0 || mb > min(s.w.hostMB, s.w.budgetMB) || len(running)+len(paused) >= ceiling {
		return false, nil
	}
	var reserved int
	if err := s.w.core.store(ctx, "reserved_memory_mb", record{"default_mb": s.w.cfg.defaultMB}, false, &reserved); err != nil {
		return false, err
	}
	budget := s.w.budgetMB - s.held()
	if reserved+mb > budget {
		return false, nil
	}
	reason := "pinned remote Agent inference"
	var observation capacity.Reading
	if !cloud {
		model := p.resolve(candidate)
		if model == "" || p.names[strings.ToLower(model)] == nil {
			return false, nil
		}
		observation = s.reading(ctx, p, p.lane(model), running, false)
		ok, why := observation.Start(len(running), len(paused), ceiling, s.w.cfg.startLoad)
		if !ok || !s.available(observation, false) {
			return false, nil
		}
		reason = why
	}
	var row record
	id := idAt(candidate, "id")
	if err := s.w.core.store(ctx, "claim_session", record{"repository_jobs_only": true, "session_id": id, "max_active": ceiling, "memory_mb": mb, "memory_budget_mb": budget, "legacy_default_mb": s.w.cfg.defaultMB}, true, &row); err != nil || row == nil {
		return false, err
	}
	if !cloud {
		s.available(observation, true)
	}
	row["memory_mb"] = mb
	s.startJob(id, func(ctx context.Context) {
		if err := s.event(ctx, id, "capacity", record{"decision": "start", "reason": reason}); err == nil {
			s.launch(ctx, row)
		}
	})
	return true, nil
}
func (s *sessionManager) owned(ctx context.Context, id int64, cid string) (containerRow, bool, error) {
	rows, err := s.w.engine.containers(ctx, true)
	if err != nil {
		return containerRow{}, false, err
	}
	for _, c := range rows {
		if c.ID == cid && c.Labels["logos.agent.session"] == fmt.Sprint(id) && c.Labels["logos.agent.helper"] == "" && c.Labels["logos.agent.screenshot"] == "" {
			return c, true, nil
		}
	}
	return containerRow{}, false, nil
}
func (s *sessionManager) freeze(ctx context.Context, row record, why string) error {
	s.yield.Lock()
	defer s.yield.Unlock()
	id, cid := idAt(row, "id"), stringAt(row, "container_id")
	r, ok, err := s.owned(ctx, id, cid)
	if err != nil || !ok || r.State != "running" {
		return err
	}
	return s.pauseOwned(ctx, row, why)
}

// A container may exit or change state after the ownership check. Only a
// confirmed pause authorizes detaching it and recording an interruption.
func (s *sessionManager) pauseOwned(ctx context.Context, row record, why string) error {
	id, cid := idAt(row, "id"), stringAt(row, "container_id")
	if err := s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(cid)+"/pause", nil, nil); err != nil {
		if statusIs(err, 404) || statusIs(err, 409) {
			log.Printf("pause not confirmed for agent session %d: %v", id, err)
			return nil
		}
		return err
	}
	net := s.w.cfg.localNet
	if remote(row) {
		net = s.w.cfg.cloudNet
	}
	var info struct {
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	_ = s.w.engine.request(ctx, "GET", "/containers/"+url.PathEscape(cid)+"/json", nil, &info)
	_ = s.w.engine.request(ctx, "POST", "/networks/"+url.PathEscape(net)+"/disconnect", record{"Container": cid, "Force": true}, nil)
	if remote(row) {
		_ = s.w.core.store(ctx, "clear_agent_inference_client_tag", record{"session_id": id}, true, nil)
	} else if ip := info.NetworkSettings.Networks[net].IPAddress; ip != "" {
		_ = s.w.core.call(ctx, "model/cancel", record{"address": ip}, nil)
	}
	if err := markPause(filepath.Join(s.w.cfg.state, fmt.Sprint(id))); err != nil {
		log.Printf("could not write pause marker for agent session %d: %q", id, err)
	}
	_, err := s.transition(ctx, id, "paused", record{"expected_status": "running", "capacity_reason": why})
	return err
}

// Pause accounting is best effort. A marker write failure must not undo the pause.
func markPause(dir string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := allowStateTraversal(dir); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "interruptions"), os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0644)
	if err != nil {
		return err
	}
	if err = f.Chmod(0644); err == nil {
		_, err = fmt.Fprintln(f, "paused")
	}
	return errors.Join(err, f.Close())
}

func (s *sessionManager) resume(ctx context.Context, row record, why string) (bool, error) {
	id, cid := idAt(row, "id"), stringAt(row, "container_id")
	r, ok, err := s.owned(ctx, id, cid)
	if err != nil {
		return false, err
	}
	if !ok || r.State == "exited" {
		return false, s.recoverJob(ctx, id, row, r)
	}
	if r.State != "paused" {
		return false, nil
	}
	net := s.w.cfg.localNet
	cloud := remote(row)
	if cloud {
		net = s.w.cfg.cloudNet
		var allowed bool
		if err = s.w.core.store(ctx, "assigned_pin_permitted", record{"session_id": id}, false, &allowed); err != nil {
			return false, err
		}
		if !allowed {
			return false, s.recordOutcome(ctx, id, -1, "The pinned remote Agent model is no longer eligible")
		}
		if err = s.w.core.store(ctx, "clear_agent_inference_client_tag", record{"session_id": id}, true, nil); err != nil {
			return false, err
		}
	}
	var info struct {
		NetworkSettings struct{ Networks map[string]any }
	}
	if err = s.w.engine.request(ctx, "GET", "/containers/"+url.PathEscape(cid)+"/json", nil, &info); err != nil {
		return false, err
	}
	if _, ok := info.NetworkSettings.Networks[net]; !ok {
		if err = s.w.engine.request(ctx, "POST", "/networks/"+url.PathEscape(net)+"/connect", record{"Container": cid}, nil); err != nil {
			return false, err
		}
	}
	disconnect := func() error {
		return s.w.engine.request(ctx, "POST", "/networks/"+url.PathEscape(net)+"/disconnect", record{"Container": cid, "Force": true}, nil)
	}
	if cloud {
		ok, err = s.transition(ctx, id, "running", record{"capacity_reason": why})
		if err != nil || !ok {
			return false, errors.Join(err, disconnect())
		}
	}
	s.publishActiveOrigin(id, time.Now(), row)
	if err = s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(cid)+"/unpause", nil, nil); err != nil {
		if cloud {
			_, rollbackErr := s.transition(ctx, id, "paused", record{"capacity_reason": "Container could not resume"})
			err = errors.Join(err, rollbackErr, disconnect())
		}
		return false, err
	}
	if cloud {
		return true, nil
	}
	return s.transition(ctx, id, "running", record{"capacity_reason": why})
}
