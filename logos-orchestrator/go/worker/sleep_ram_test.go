package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
)

func TestSleepReservesHostRAMForStartsAndRestores(t *testing.T) {
	f := residentFixture()
	f["host_memory"].(map[string]any)["available_mb"] = hostMarginMB + 19000
	r, s, _ := residentRegistry(t, f)
	l := s.residency.rows[0]
	job := &restoreWork{command: "sleep_lane", model: l.Model, id: l.ID}
	action := &residencyAction{model: l.Model, lane: l.ID, command: job.command}
	// The profile has no transfer measurement. Moving 20,000 MiB of
	// loaded VRAM minus 1,000 MiB retained fits exactly.
	if !r.canRestore(s, job, action) {
		t.Fatal("restore sleep should fit at the boundary")
	}
	s.cold = &coldProposal{model: l.Model, action: "add_lane", hostMB: 1}
	if canSleep(s, l, 1) {
		t.Fatal("sleep spent a pending replica's RAM")
	}
	s.cold = nil
	s.restorePins = map[string]map[string]restorePin{"*": {"missing": {model: "org/model"}}}
	p := s.residency.profiles["org/model"]
	p.Host = 1000
	s.residency.profiles["org/model"] = p
	if r.canRestore(s, job, action) {
		t.Fatal("sleep spent RAM reserved for a missing locked lane")
	}
}

func TestLastFreshReplicaStaysAwakeUntilReclaim(t *testing.T) {
	f := residentFixture()
	l := f["lanes"].([]any)[0].(map[string]any)
	l["last_cold_load_s"], l["last_wake_from_sleep_s"], l["host_ram_mb"] = 20, nil, 42000
	f["lanes"] = []any{l,
		map[string]any{"lane_id": "resumed", "model": "resident", "gpu_devices": "1", "runtime_state": "loaded", "last_wake_from_sleep_s": 2},
		map[string]any{"lane_id": "parked", "model": "resident", "gpu_devices": "2", "runtime_state": "sleeping", "sleep_state": "sleeping"},
	}
	f["max_lanes"] = 4
	f["host_memory"].(map[string]any)["available_mb"] = 20000
	p := f["model_profiles"].(map[string]any)["resident"].(map[string]any)
	p["sleep_l1_transient_host_ram_mb"], p["host_ram_residual_mb"] = 70000, 142000
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "simple"
	if a := r.idleSleep(s, now); a != nil {
		t.Fatal("idle timer displaced the last fresh replica", a)
	}
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.command != "delete_lane" || a.lane != "main" {
		t.Fatal("a required GPU release must unload when sleep cannot fit", a)
	}
	s.lockUpdates = map[string]lockRevision{"main": {held: true}}
	if a := r.reclaim(s, "org/model", now, false); a != nil {
		t.Fatal("reclaimed a locked replica", a)
	}
}

func TestSleepAndTargetLoadShareHostBudget(t *testing.T) {
	f := residentFixture()
	f["model_profiles"].(map[string]any)["org/model"].(map[string]any)["host_ram_mb"] = 10000
	f["host_memory"].(map[string]any)["available_mb"] = hostMarginMB + 19000 + 9999
	r, s, now := residentRegistry(t, f)
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.command != "delete_lane" {
		t.Fatal("sleep would leave too little RAM for the target", a)
	}
}

func TestAdminForcedSleepRechecksHeadroomBeforeWriting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.report()
		api := API{Registry: p.r, Identities: laneAuth{}, AllowInsecure: true, LaneHolds: testHolds{}}
		mux := http.NewServeMux()
		api.Routes(mux)
		p.s.writing <- struct{}{}
		go func() {
			w := httptest.NewRecorder()
			body := `{"logos_key":"admin","provider_id":7,"lane_id":"main","level":1,"mode":"force"}`
			mux.ServeHTTP(w, httptest.NewRequestWithContext(p.ctx, "POST", nodePath+"lanes/sleep", strings.NewReader(body)))
			p.done <- w
		}()
		synctest.Wait()
		p.data["host_memory"].(map[string]any)["available_mb"] = 20000
		p.report()
		<-p.s.writing
		p.check(409, "", "host RAM")
	})
}

func TestDrainUnloadsAfterWorkerDeclinesBeforeOffload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.start()
		cmd := p.command("sleep_lane")
		p.lane()["transition"] = "draining"
		p.data["lifecycle_revision"] = 4
		p.report()
		if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Reason: hostRAMPressure, Error: "not enough host RAM", LifecycleRevision: new(int64(5))}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !p.blocked() || len(p.store.events) > 0 {
			t.Fatal("drain did not wait for the worker to finish refusing sleep")
		}
		delete(p.lane(), "transition")
		p.data["lifecycle_revision"] = 5
		p.report()
		p.ack(p.command("delete_lane"))
		p.data["lanes"] = []any{}
		p.report()
		p.check(200, "unloaded", "headroom")
	})
}

func TestAdminSleepKeepsReservationAfterCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.report()
		ctx, cancel := context.WithCancel(p.ctx)
		defer cancel()
		call := operatorRequest(ctx, Operations{Registry: p.r, Store: p.store, Secret: "ops"})
		go func() { p.done <- call("lanes/sleep", `{"provider_id":7,"lane_id":"main"}`) }()
		cmd := p.command("sleep_lane")
		cancel()
		synctest.Wait()
		if len(p.done) == 0 || !p.blocked() {
			t.Fatal("the caller should return while the worker still holds the lane")
		}
		if err := p.r.receive(p.s, Frame{Type: "command_result", ID: cmd.ID, Success: true, LifecycleRevision: new(int64(9))}); err != nil {
			t.Fatal(err)
		}
		p.data["lifecycle_revision"] = 8
		p.report()
		synctest.Wait()
		if !p.blocked() {
			t.Fatal("released the reservation on a stale status")
		}
		p.lane()["sleep_state"] = "sleeping"
		p.data["lifecycle_revision"] = 9
		p.report()
		synctest.Wait()
		if p.blocked() {
			t.Fatal("did not release the reservation on the confirmed sleep")
		}
	})
}
