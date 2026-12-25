package worker

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"
)

func TestLoadFailureFollowsTheAffectedReplica(t *testing.T) {
	for _, reported := range []bool{false, true} {
		name := "worker reports error"
		if !reported {
			name = "unconfirmed command"
		}
		t.Run(name, func(t *testing.T) {
			f := simpleFixture()
			f["max_lanes"] = 4
			f["lanes"].([]any)[0].(map[string]any)["lane_id"] = "planner-resident"
			r, s, now := residentRegistry(t, f)
			s.life = t.Context()
			r.coldLoadDelay = time.Minute
			r.warmQueue = nil
			r.planner.mode = "demand"
			r.planner.replicate = true
			r.demand = map[string]*modelDemand{"resident": {score: 3, updated: now}}
			p := r.replicaPlan(s, "resident", now)
			if p == nil || p.lane != "planner-resident-2" {
				t.Fatalf("no replica plan: %+v", p)
			}
			key := coldKey{s.Provider, p.model}
			if !reported {
				// Refuse the action before transport, then deliver status
				// updates for the same ID through the regular registry path.
				r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return false, nil })
				s.cold, s.extra = p, p
				r.runCold(s, p)
				r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
				if s.cold != nil || s.extra != nil || !now.Before(r.coldCooldown[key]) {
					t.Fatal("failed reservation was not released with a cooldown")
				}
			}
			sibling := map[string]any{"lane_id": p.lane, "model": "resident", "gpu_devices": "0", "runtime_state": "error"}
			f["lanes"] = append(f["lanes"].([]any), sibling)
			status := func(state string) {
				t.Helper()
				sibling["runtime_state"] = state
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
					t.Fatal(err)
				}
			}
			if reported {
				status("error")
			} else {
				status("starting")
			}
			until := r.coldCooldown[key]
			if !now.Before(until) {
				t.Fatal("no backoff recorded")
			}
			if reported {
				status("error")
			}
			status("starting")
			if r.coldCooldown[key] != until {
				t.Fatal("repeated report shifted the deadline")
			}
			r.coldCooldown[key] = now.Add(-time.Second)
			status("starting")
			if !now.Before(r.coldCooldown[key]) || r.replicaPlan(s, p.model, now) != nil {
				t.Error("a stuck lane outlived its cooldown")
			}
			status("running")
			next := r.replicaPlan(s, p.model, now)
			if _, held := r.coldCooldown[key]; held || next == nil || next.lane != "planner-resident-3" {
				t.Fatalf("late confirmation did not release backoff: %+v", next)
			}
		})
	}
}

func TestFailedFirstLaneLeavesWorker(t *testing.T) {
	f := coldFixture()
	r, s, now := residentRegistry(t, f)
	r.coldLoadDelay = time.Minute
	key := coldKey{s.Provider, "org/model"}
	providers := []int64{s.Provider}
	status := func(rows ...any) {
		t.Helper()
		f["lanes"] = append([]any{}, rows...)
		if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
			t.Fatal(err)
		}
	}
	id := "planner-org_model"
	row := map[string]any{"model": key.model, "lane_id": id, "runtime_state": "error", "gpu_devices": "1,2"}
	status(row)
	if !now.Before(r.coldCooldown[key]) {
		t.Fatal("worker error was never recorded")
	}
	if _, p := r.coldCandidateLocked(key.model, providers, nil); p != nil {
		t.Fatal("reloaded an errored model")
	}
	r.coldCooldown[key] = now.Add(-time.Second)
	status()
	if _, p := r.coldCandidateLocked(key.model, providers, nil); p == nil || p.lane != id {
		t.Fatal("lost the freed first lane ID")
	}
	row["runtime_state"] = "starting"
	status(row)
	if now.Before(r.coldCooldown[key]) {
		t.Fatal("a new start inherited a departed lane's failure")
	}
}

func TestStalledLoadReportsTheAffectedLaneOncePerCooldown(t *testing.T) {
	f := simpleFixture()
	f["lanes"] = append(f["lanes"].([]any), map[string]any{
		"lane_id": "replica-2", "model": "resident", "runtime_state": "starting", "gpu_devices": "1",
	})
	r, s, now := residentRegistry(t, f)
	r.coldLoadDelay = time.Minute
	key := coldKey{s.Provider, "resident"}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)

	r.reconcileLoadFailures(s, now) // An ordinary start is not a failure.
	r.markFailedLoad(s, key.model, "replica-2", now)
	r.reconcileLoadFailures(s, now.Add(time.Second))
	r.reconcileLoadFailures(s, now.Add(time.Minute))
	r.reconcileLoadFailures(s, now.Add(61*time.Second))
	// Once confirmed, an unrelated later start must not inherit the warning.
	s.residency.rows[1].State = "running"
	r.reconcileLoadFailures(s, now.Add(62*time.Second))
	s.residency.rows[1].State = "starting"
	r.reconcileLoadFailures(s, now.Add(3*time.Minute))
	log.SetOutput(previous)
	if line := output.String(); strings.Count(line, "replica-2") != 1 || !strings.Contains(line, "not serving") {
		t.Fatalf("expected one warning identifying the stalled lane, got %q", line)
	}
}
