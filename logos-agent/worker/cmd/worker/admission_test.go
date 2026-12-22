package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"logos.local/agent/capacity"
)

// The scheduler must recheck the store and the daemon on every pass. A
// successful peek never guarantees that this worker will win the claim.
type admissionFixture struct {
	manager                 *sessionManager
	mode, containerState    string
	permission, failUnpause bool
	sessions                []record
	deployments             []record
	candidate, snapshot     record
	reserved                int
	claims                  []record
	actions                 []string
}

func newAdmission(t *testing.T) *admissionFixture {
	t.Helper()
	t.Setenv("LOGOS_AGENT_DEFAULT_MODEL", "")
	s := followupFixture(t, record{}).s
	s.w.cfg.defaultMB = 128
	s.w.cfg.startLoad = .5
	s.w.cfg.pauseLoad = .8
	s.w.cfg.localNet = "local"
	s.w.cfg.cloudNet = "cloud"
	s.w.hostMB, s.w.budgetMB = 1024, 512
	a := &admissionFixture{manager: s, permission: true,
		deployments: []record{{"model_name": "small", "aliases": "small-v1, local-most-powerful", "provider_type": "logosnode", "provider_id": 1, "model_id": 7}},
		snapshot:    record{"logosnode": record{"providers": record{"1": record{"models": record{"7": record{"loaded": true, "active": 0, "max_capacity": 4}}}}}},
	}
	s.w.core.http.Transport = roundTrip(a.store)
	s.w.engine = &engine{owner: "owner", http: &http.Client{Transport: roundTrip(a.docker)}}
	return a
}

func (a *admissionFixture) store(req *http.Request) (*http.Response, error) {
	var args record
	decoder := json.NewDecoder(req.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil {
		return nil, err
	}
	var value any
	switch op := filepath.Base(req.URL.Path); op {
	case "agent_key_id":
		value = 5
	case "reachable_deployments":
		value = a.deployments
	case "snapshot":
		value = a.snapshot
	case "get_controls":
		value = record{"mode": a.mode, "max_parallel": 3}
	case "get_session":
		for _, row := range a.sessions {
			if idAt(row, "id") == idAt(args, "session_id") {
				value = row
			}
		}
	case "add_event":
		value = nil
	case "sessions_in_status":
		var matching []record
		for _, row := range a.sessions {
			if row["status"] == args["status"] {
				matching = append(matching, row)
			}
		}
		value = matching
	case "has_waiting_remote_sessions":
		value = false
	case "next_queued_session":
		if args["repository_jobs_only"] != true {
			return nil, fmt.Errorf("unsafe selection %v", args)
		}
		value = a.candidate
	case "reserved_memory_mb":
		value = a.reserved
	case "claim_session":
		a.claims = append(a.claims, args)
	case "assigned_pin_permitted":
		value = a.permission
	case "clear_agent_inference_client_tag", "cancel":
		a.actions = append(a.actions, op)
	case "transition_session":
		a.actions = append(a.actions, stringAt(args, "target"))
		for _, row := range a.sessions {
			if idAt(row, "id") == idAt(args, "session_id") {
				row["status"] = args["target"]
			}
		}
		value = true
	default:
		return nil, fmt.Errorf("unexpected core path %s", req.URL.Path)
	}
	return response(200, value), nil
}

func (a *admissionFixture) docker(req *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
	switch path {
	case "containers/json":
		labels := record{ownerLabel: "owner", "logos.agent.managed": "true", "logos.agent.session": "42"}
		return response(200, []record{{"Id": "box", "Labels": labels, "State": a.containerState}}), nil
	case "containers/box/json":
		net := record{}
		if a.containerState == "running" {
			net["local"] = record{"IPAddress": "192.0.2.1"}
		}
		return response(200, record{"NetworkSettings": record{"Networks": net}}), nil
	case "containers/box/stop", "containers/box", "containers/box/pause", "containers/box/unpause", "networks/cloud/connect", "networks/local/connect", "networks/cloud/disconnect", "networks/local/disconnect":
		a.actions = append(a.actions, path)
		if a.failUnpause && strings.HasSuffix(path, "/unpause") {
			return response(500, record{"message": "fixture refused resume"}), nil
		}
		return response(204, nil), nil
	default:
		return nil, fmt.Errorf("unexpected daemon request %s", path)
	}
}

func TestSchedulerAdmissionChecksCurrentLaneAndBudgets(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	p, err := s.policy(t.Context())
	if err != nil || !p.allowed || p.defaultName != "local-most-powerful" || len(p.lane(" SMALL-V1 ")) != 1 || len(p.lane("absent")) != 0 || len(p.lane("")) != 1 {
		t.Fatal(p, err)
	}
	a.candidate = record{"id": 42, "model": "small-v1"}
	if err = s.schedule(t.Context()); err != nil || len(a.claims) != 1 {
		t.Fatal(err, a.claims)
	}
	claim := a.claims[0]
	if idAt(claim, "session_id") != 42 || idAt(claim, "memory_mb") != 128 || idAt(claim, "memory_budget_mb") != 512 || idAt(claim, "max_active") != 3 || claim["repository_jobs_only"] != true {
		t.Fatal(claim)
	}
	for _, change := range []func(){
		func() { a.mode = "paused" },
		func() { a.mode = "draining" },
		func() { a.mode = ""; a.candidate["model"] = "forbidden" },
		func() { a.candidate["model"] = "small"; a.reserved = 400 },
		func() { a.reserved = 0; a.candidate["memory_override_mb"] = 1024 },
		func() { delete(a.candidate, "memory_override_mb"); a.candidate["inference_model_id"] = 7 },
		func() { delete(a.candidate, "inference_model_id"); a.deployments[0]["provider_type"] = "cloud" },
		func() { a.deployments[0]["provider_type"] = "node"; a.snapshot = nil },
	} {
		change()
		if err = s.schedule(t.Context()); err != nil || len(a.claims) != 1 {
			t.Fatalf("%v %v %v", err, a.candidate, a.claims)
		}
	}
}

func TestAdmissionNeedsFreshObservationAfterPressure(t *testing.T) {
	t.Setenv("LOGOS_AGENT_CAPACITY_RESUME_QUIET_S", "0")
	s := newAdmission(t).manager
	first := []capacity.Marker{{"lane", "epoch", "1"}}
	r := capacity.Reading{OK: true, Dynamic: true, Reclaimable: true, Samples: first, Observations: first}
	s.observe(r)
	if s.stable(r) || !s.available(r, true) || s.available(r, false) {
		t.Fatal("reused a spent observation")
	}
	r.Samples = []capacity.Marker{{"lane", "epoch", "2"}}
	if !s.stable(r) || !s.available(r, false) {
		t.Fatal("fresh observation not admitted")
	}
	r.QueueTotal = 1
	s.observe(r)
	if s.stable(r) {
		t.Fatal("backlog did not end quiet period")
	}
}

func TestLocalPauseAndResumeRevalidateOwnership(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	a.containerState = "running"
	row := record{"id": 42, "status": "running", "model": "small", "container_id": "box", "active_seconds": 42}
	a.sessions = []record{row}
	// Reproduce a worker started with umask 077 without changing the process-wide mask.
	dir := filepath.Join(s.w.cfg.state, "42")
	marker := filepath.Join(dir, "interruptions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("paused\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot := a.snapshot
	a.snapshot = record{"logosnode": record{"providers": record{"1": record{"models": record{"7": record{"loaded": true, "active": 4, "queue_depth": 3, "max_capacity": 4}}}}}}
	if err := s.watchCapacity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if row["status"] != "paused" || !slices.Equal(a.actions, []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}) {
		t.Fatal(row, a.actions)
	}
	data, err := os.ReadFile(marker)
	if err != nil || strings.Count(string(data), "\n") != 2 {
		t.Fatal(err, string(data))
	}
	for path, bit := range map[string]os.FileMode{dir: 0001, marker: 0004} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&bit == 0 || info.Mode().Perm()&0022 != 0 {
			t.Errorf("workspace cannot read its pause count safely: %v %v", info, err)
		}
	}
	a.actions = nil
	a.containerState = "paused"
	a.snapshot = snapshot
	if err := s.schedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	if row["status"] != "running" || !slices.Equal(a.actions, []string{"networks/local/connect", "containers/box/unpause", "running"}) {
		t.Fatal(row, a.actions)
	}
	if _, err := os.Stat(filepath.Join(s.w.cfg.state, "42", "active-origin")); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteResumeRequiresPin(t *testing.T) {
	a := newAdmission(t)
	row := record{"id": 42, "status": "paused", "inference_provider_id": 1, "container_id": "box", "no_push": true}
	a.sessions = []record{row}
	a.containerState = "paused"
	a.permission = false
	if err := a.manager.schedule(t.Context()); err != nil || row["status"] != "failed" || a.manager.held() != 0 {
		t.Fatal(err, row, a.actions)
	}
	// The paused process can only be thawed for cleanup after losing its pin.
	if !slices.Equal(a.actions, []string{"failed", "containers/box/unpause", "containers/box/stop", "containers/box"}) {
		t.Fatal("revoked session was reattached or left alive", a.actions)
	}
}

func TestRemoteResumeRollsBackOnFailure(t *testing.T) {
	a := newAdmission(t)
	row := record{"id": 42, "status": "paused", "inference_provider_id": 1, "container_id": "box"}
	a.sessions = []record{row}
	a.containerState = "paused"
	a.failUnpause = true
	if err := a.manager.schedule(t.Context()); err == nil {
		t.Fatal("lost daemon error")
	}
	expected := []string{"clear_agent_inference_client_tag", "networks/cloud/connect", "running", "containers/box/unpause", "paused", "networks/cloud/disconnect"}
	if row["status"] != "paused" || !slices.Equal(a.actions, expected) {
		t.Fatal(row, a.actions)
	}
}

func TestParallelUsesBudgetAndOperatorLimit(t *testing.T) {
	s := newAdmission(t).manager
	s.w.cfg.defaultMB = 1024
	s.w.budgetMB = 24576
	if n, mb := s.parallel(record{}, record{}); n != 24 || mb != 1024 {
		t.Fatal(n, mb)
	}
	if n, mb := s.parallel(record{}, record{"memory_override_mb": 4096}); n != 48 || mb != 4096 {
		t.Fatal(n, mb)
	}
	if n, mb := s.parallel(record{"max_parallel": 3, "session_memory_mb": 2048}, record{}); n != 3 || mb != 2048 {
		t.Fatal(n, mb)
	}
}

func TestCapacityTimeoutConfirmation(t *testing.T) {
	t.Setenv("LOGOS_AGENT_CAPACITY_TIMEOUT_S", "1")
	local := []record{{"model": "small"}}
	for _, tc := range []struct {
		name     string
		running  []record
		discount bool
		attempts int
		ok       bool
	}{
		{"timeout", local, true, 2, true},
		{"upstream timeout", local, true, 2, true},
		{"busy", local, true, 2, true},
		{"stale", local, true, 2, false},
		{"legacy", local, true, 2, false},
		{"timeout twice", local, true, 2, false},
		{"unavailable", local, true, 1, false},
		{"admission", local, false, 1, false},
		{"idle", nil, true, 1, false},
		{"remote", []record{{"inference_model_id": 7}}, true, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAdmission(t)
			calls := 0
			a.manager.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				calls++
				if tc.name == "unavailable" {
					return response(503, nil), nil
				}
				if calls == 1 && tc.name == "upstream timeout" {
					r := response(503, nil)
					r.Header = http.Header{"X-Logos-Worker-Error": []string{"capacity-timeout"}}
					return r, nil
				}
				if calls == 1 || tc.name == "timeout twice" {
					return nil, context.DeadlineExceeded
				}
				if d, ok := req.Context().Deadline(); !ok || time.Until(d) > 500*time.Millisecond {
					t.Error("unbounded retry")
				}
				if tc.name == "legacy" {
					return response(200, a.snapshot), nil
				}
				now := time.Now()
				if tc.name == "stale" {
					now = now.Add(-time.Hour)
				}
				queued := 1
				if tc.name == "busy" {
					queued++
				}
				model := record{"loaded": true, "model_name": "small", "queue_depth": queued, "queued_by_api_key": record{"5": 1}, "engine_lanes": []record{{"runtime_state": "running", "requests_running": 0, "queue_waiting": 0}}, "admission": record{"can_admit": true, "batch_limit": 3}}
				provider := record{"runtime": record{"session_id": "fixture", "observed_at": now, "online": true}, "models": record{"7": model}}
				return response(200, record{"logosnode": record{"providers": record{"1": provider}}}), nil
			})
			got := a.manager.reading(t.Context(), policy{key: "5"}, nil, tc.running, tc.discount)
			if calls != tc.attempts || got.OK != tc.ok {
				t.Fatal(calls, got)
			}
			if pause, _ := got.Pause(.8); pause != (!tc.ok || tc.name == "busy") {
				t.Fatal("unexpected pressure", got)
			}
		})
	}
}

func TestOperatorPauseSkipsCapacityWait(t *testing.T) {
	for _, watch := range []bool{false, true} {
		a := newAdmission(t)
		a.mode = "paused"
		a.containerState = "running"
		a.sessions = []record{{"id": 42, "status": "running", "model": "small", "container_id": "box"}}
		a.manager.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if filepath.Base(req.URL.Path) == "snapshot" {
				t.Error("requested a snapshot before operator pause")
			}
			return a.store(req)
		})
		run := a.manager.schedule
		if watch {
			run = a.manager.watchCapacity
		}
		if err := run(t.Context()); err != nil || a.sessions[0]["status"] != "paused" {
			t.Fatal(err, a.sessions)
		}
	}
}

func TestSessionLoadUsesCanonicalNameAndDefaultLane(t *testing.T) {
	a := newAdmission(t)
	a.deployments = append(a.deployments, record{"model_name": "other", "provider_type": "logosnode", "provider_id": 1, "model_id": 8})
	m := record{"loaded": true, "model_name": "small", "active": 2, "max_capacity": 2}
	a.snapshot = record{"logosnode": record{"providers": record{"1": record{"models": record{
		"7": m,
		"8": record{"loaded": true, "model_name": "other", "active": 1, "queue_depth": 4, "max_capacity": 1},
	}}}}}
	p, err := a.manager.policy(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	running := []record{{"model": " SMALL-V1 "}, {"model": nil}, {"model": "small", "inference_provider_id": 2}}
	got := a.manager.capacityFor(t.Context(), p, running, nil)
	if !got.OK || got.OwnSlots != 2 || got.BusySlots != 0 || got.QueueTotal != 0 {
		t.Fatalf("unrelated traffic or the runner's own requests caused pressure: %+v", got)
	}
	m["queue_depth"] = 1
	got = a.manager.capacityFor(t.Context(), p, running, nil)
	if got.QueueTotal != 1 {
		t.Fatalf("a remote session hid a local user waiter: %+v", got)
	}
}

func TestAdmissionChecksOnlyTheCandidateWhenNoLocalSessionIsRunning(t *testing.T) {
	for _, remoteRunning := range []bool{false, true} {
		a := newAdmission(t)
		a.deployments = append(a.deployments, record{"model_name": "other", "provider_type": "logosnode", "provider_id": 1, "model_id": 8})
		a.candidate = record{"id": 42, "model": nil}
		if remoteRunning {
			a.sessions = []record{{"id": 43, "status": "running", "inference_provider_id": 2}}
		}
		m := readyModel("small")
		a.snapshot = liveSnapshot(record{"1": liveProvider(time.Now(), record{
			"7": m, "8": record{"model_name": "other", "loaded": true},
		})})
		if err := a.manager.schedule(t.Context()); err != nil || len(a.claims) != 1 {
			t.Errorf("missing telemetry on an unrelated lane prevented admission, remote running=%v: %v %v", remoteRunning, err, a.claims)
		}
		delete(m, "engine_lanes")
		a.claims = nil
		if err := a.manager.schedule(t.Context()); err != nil || len(a.claims) != 0 {
			t.Errorf("admitted without candidate telemetry: %v %v", err, a.claims)
		}
	}
}

func TestRemoteRunningSessionDoesNotPreventLocalResume(t *testing.T) {
	a := newAdmission(t)
	a.containerState = "paused"
	row := record{"id": 42, "status": "paused", "container_id": "box", "model": "small"}
	a.sessions = []record{row, {"id": 43, "status": "running", "inference_provider_id": 2}}
	if err := a.manager.schedule(t.Context()); err != nil || row["status"] != "running" {
		t.Fatal(err, row, a.actions)
	}
}

func readyModel(name string) record {
	return record{
		"loaded": true, "model_name": name,
		"engine_lanes": []record{{"runtime_state": "running", "requests_running": 0, "queue_waiting": 0}},
		"admission":    record{"can_admit": true, "batch_limit": 2},
	}
}

func liveProvider(observed time.Time, models record) record {
	return record{
		"runtime": record{"online": true, "session_id": "fixture", "observed_at": observed},
		"models":  models,
	}
}

func liveSnapshot(providers record) record {
	return record{"logosnode": record{"providers": providers}}
}

func TestAdmissionUsesConfiguredObservationAge(t *testing.T) {
	for _, tc := range []struct {
		limit  string
		age    time.Duration
		claims int
	}{
		{"5", 15 * time.Second, 0},
		{"90", 45 * time.Second, 1},
	} {
		t.Setenv("LOGOS_AGENT_CAPACITY_STALE_AFTER_S", tc.limit)
		a := newAdmission(t)
		a.candidate = record{"id": 42}
		a.snapshot = liveSnapshot(record{"1": liveProvider(time.Now().Add(-tc.age), record{"7": readyModel("small")})})
		if err := a.manager.schedule(t.Context()); err != nil || len(a.claims) != tc.claims {
			t.Errorf("limit=%ss observation age=%s claims=%d want %d err=%v", tc.limit, tc.age, len(a.claims), tc.claims, err)
		}
	}
}

func TestPausedSessionRequiresNewLocalObservationBeforeQueuedWork(t *testing.T) {
	t.Setenv("LOGOS_AGENT_CAPACITY_RESUME_QUIET_S", "0")
	for _, withPeer := range []bool{false, true} {
		a := newAdmission(t)
		a.containerState = "paused"
		paused := record{"id": 42, "status": "paused", "container_id": "box", "model": "small"}
		a.sessions = []record{paused}
		a.candidate = record{"id": 44, "model": "small"}
		now := time.Now()
		providers := record{"1": liveProvider(now.Add(-time.Second), record{"7": readyModel("small")})}
		a.snapshot = liveSnapshot(providers)
		if withPeer {
			a.sessions = append(a.sessions, record{"id": 43, "status": "running", "model": "other"})
			a.deployments = append(a.deployments, record{"model_name": "other", "provider_type": "logosnode", "provider_id": 2, "model_id": 8})
			providers["2"] = liveProvider(now, record{"8": readyModel("other")})
		}
		if err := a.manager.schedule(t.Context()); err != nil || len(a.claims) != 0 || paused["status"] != "paused" {
			t.Errorf("first observation allowed work, peer=%v: %v %v %v", withPeer, err, a.claims, paused)
			continue
		}
		providers["1"] = liveProvider(now, record{"7": readyModel("small")})
		if err := a.manager.schedule(t.Context()); err != nil || len(a.claims) != 0 || paused["status"] != "running" {
			t.Errorf("fresh observation failed to resume existing work first, peer=%v: %v %v %v", withPeer, err, a.claims, paused)
		}
	}
}

func TestLostRemoteTransitionDetachesBeforeThaw(t *testing.T) {
	a := newAdmission(t)
	a.containerState = "paused"
	row := record{"id": 42, "status": "paused", "inference_provider_id": 1, "container_id": "box"}
	a.manager.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if filepath.Base(req.URL.Path) == "transition_session" {
			return response(200, false), nil
		}
		return a.store(req)
	})
	ok, err := a.manager.resume(t.Context(), row, "test")
	if err != nil || ok || !slices.Equal(a.actions, []string{"clear_agent_inference_client_tag", "networks/cloud/connect", "networks/cloud/disconnect"}) {
		t.Fatal(err, ok, a.actions)
	}
}

func TestOneLogicalModelAcrossProvidersNeedsNoDefault(t *testing.T) {
	a := newAdmission(t)
	delete(a.deployments[0], "aliases")
	a.deployments = append(a.deployments, record{"model_name": "SMALL", "provider_type": "logosnode", "provider_id": 2, "model_id": 8})
	p, err := a.manager.policy(t.Context())
	if err != nil || p.defaultName != "small" || len(p.lane(p.defaultName)) != 2 {
		t.Fatal(err, p)
	}
}

func TestPolicyLossPausesRunningLocalSessions(t *testing.T) {
	for _, pass := range []string{"watch", "schedule"} {
		for _, fault := range []string{"revoked", "catalog read refused", "cloud after local"} {
			t.Run(pass+"/"+fault, func(t *testing.T) {
				a := newAdmission(t)
				a.containerState = "running"
				row := record{"id": 42, "status": "running", "model": "small", "container_id": "box"}
				a.sessions = []record{row}
				a.manager.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					switch filepath.Base(req.URL.Path) {
					case "agent_key_id":
						if fault == "revoked" {
							return response(200, nil), nil
						}
					case "reachable_deployments":
						if fault == "catalog read refused" {
							return response(403, nil), nil
						}
						if fault == "cloud after local" {
							return response(200, append(a.deployments, record{"provider_type": "cloud", "model_name": "small", "provider_id": 2, "model_id": 7})), nil
						}
					}
					return a.store(req)
				})
				run := a.manager.watchCapacity
				if pass == "schedule" {
					run = a.manager.schedule
				}
				if err := run(t.Context()); err != nil || row["status"] != "paused" || !slices.Equal(a.actions, []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}) {
					t.Fatalf("loss of local permission: status %v, actions %v, error %v", row["status"], a.actions, err)
				}
				a.containerState = "paused"
				a.actions = nil
				if err := a.manager.schedule(t.Context()); err != nil || len(a.actions) != 0 || len(a.claims) != 0 {
					t.Fatalf("resumed without permission: actions %v claims %v error %v", a.actions, a.claims, err)
				}
			})
		}
	}
}
