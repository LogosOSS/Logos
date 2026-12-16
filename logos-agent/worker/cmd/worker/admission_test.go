package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	case "containers/box/pause", "containers/box/unpause", "networks/cloud/connect", "networks/local/connect", "networks/cloud/disconnect", "networks/local/disconnect":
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
	snapshot := a.snapshot
	a.snapshot = record{"logosnode": record{"providers": record{"1": record{"models": record{"7": record{"loaded": true, "active": 4, "queue_depth": 3, "max_capacity": 4}}}}}}
	if err := s.watchCapacity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if row["status"] != "paused" || !slices.Equal(a.actions, []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}) {
		t.Fatal(row, a.actions)
	}
	data, err := os.ReadFile(filepath.Join(s.w.cfg.state, "42", "interruptions"))
	if err != nil || len(data) == 0 {
		t.Fatal(err)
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

func TestRemoteResumeRequiresPinAndRollsBackOnFailure(t *testing.T) {
	a := newAdmission(t)
	row := record{"id": 42, "status": "paused", "inference_provider_id": 1, "container_id": "box"}
	a.sessions = []record{row}
	a.containerState = "paused"
	a.permission = false
	if err := a.manager.schedule(t.Context()); err != nil || len(a.actions) != 0 {
		t.Fatal(err, a.actions)
	}
	a.permission = true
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
