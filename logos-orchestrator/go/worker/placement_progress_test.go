package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestNewlyIdleLaneHintsQueuedDemandOnce(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		want     int
	}{{"idle", 1}, {"canceled", 0}, {"other provider", 0}, {"other model", 0}, {"leased", 0}, {"restoring", 0}, {"simple", 0}, {"lru", 0}} {
		t.Run(tc.scenario, func(t *testing.T) {
			f := residentFixture()
			lane := f["lanes"].([]any)[0].(map[string]any)
			lane["active_requests"] = 1
			r, s, _ := residentRegistry(t, f)
			r.planner.mode = "demand"
			s.demandWake = make(chan struct{}, 2)
			w := r.warmQueue["org/model"][0]
			switch tc.scenario {
			case "canceled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				w.ctx = ctx
			case "other provider":
				w.providers = []int64{8}
			case "other model":
				lane["model"] = "substitute"
			case "leased":
				s.warm.active["main"] = 1
			case "restoring":
				s.restorePending = true
			case "simple", "lru":
				r.planner.mode = tc.scenario
			}
			lane["active_requests"] = 0
			for range 2 {
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
					t.Fatal(err)
				}
			}
			if len(s.demandWake) != tc.want || r.demandPending {
				t.Fatalf("capacity hints=%d, demand decay=%v", len(s.demandWake), r.demandPending)
			}
		})
	}
}

func TestPlacementContinuationChecksLiveCapacityAndWaiters(t *testing.T) {
	for _, scenario := range []string{"fits", "unchanged capacity", "needs another release", "full unload", "sustained wait", "extra victim", "abandoned", "restoring", "busy"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := residentFixture()
				if scenario == "fits" {
					f = coldFixture()
				}
				if scenario == "full unload" || scenario == "sustained wait" || scenario == "extra victim" {
					f["lanes"].([]any)[0].(map[string]any)["sleep_mode_enabled"] = false
				}
				r, s, _ := residentRegistry(t, f)
				r.planner.mode = "demand"
				r.planner.eviction.v2 = true
				r.coldApply = false
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s.life = ctx
				s.pending = make(map[string]pendingCommand)
				switch scenario {
				case "sustained wait", "extra victim":
					r.warmQueue["org/model"][0].arrived = time.Now().Add(-time.Hour)
				case "busy":
					s.warm.active["main"] = 1
				case "restoring":
					s.restorePending = true
				case "abandoned":
					delete(r.warmQueue, "org/model")
				}
				r.mu.Lock()
				if scenario == "full unload" {
					if next := r.reclaim(s, "org/model", time.Now(), false); next == nil || next.command != "delete_lane" {
						t.Fatal("expected an eligible full unload on a regular planner pass")
					}
				}
				done := &residencyAction{target: "org/model", lane: "other"}
				if scenario != "extra victim" {
					done.nextLane, done.nextModel = "main", "resident"
				}
				r.continuePlacement(s, done, scenario != "unchanged capacity")
				cold, release := s.cold, s.residency.action
				if scenario == "sustained wait" && release != nil {
					if !r.needResidency(s, release) {
						t.Fatal("lost eligible follow-up stop")
					}
					r.warmQueue["org/model"][0].arrived = time.Now()
					if r.needResidency(s, release) {
						t.Fatal("new request inherited a previous waiter's right to stop a lane")
					}
				}
				r.mu.Unlock()
				wantRelease := scenario == "needs another release" || scenario == "sustained wait"
				if (cold != nil) != (scenario == "fits") || (release != nil) != wantRelease {
					t.Fatalf("load=%v, release=%v", cold, release)
				}
				// Stop the in-memory session before any command is sent.
				cancel()
				synctest.Wait()
			})
		})
	}
}

func TestFullUnloadRechecksSustainedDemand(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "2")
	for _, scenario := range []string{"at budget", "before", "canceled", "wrong provider", "resident waiting", "low score", "static", "legacy", "locked", "sleep capable"} {
		t.Run(scenario, func(t *testing.T) {
			r, s, now := idleReclaimFixture(t, false, 2, 8, 1)
			r.planner.coldTenure = 15 * time.Second
			l := &s.residency.rows[0]
			l.SleepEnabled = false
			// Prefer a learned start for the victim and a calibrated cost for
			// the target. An old unrelated waiter must not qualify the new one.
			r.latency = map[latencyKey]latencyValue{{"resident", 7, "cold"}: {20, 1}}
			p := s.residency.profiles["org/model"]
			p.ColdSeconds = 35
			s.residency.profiles["org/model"] = p
			w := r.warmQueue["org/model"][0]
			w.arrived = now.Add(-110 * time.Second)
			switch scenario {
			case "before":
				w.arrived = w.arrived.Add(time.Nanosecond)
			case "canceled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				w.ctx = ctx
			case "wrong provider":
				w.providers = []int64{8}
			case "resident waiting":
				r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}, arrived: now})
			case "low score":
				r.demand["org/model"].score = .01
			case "static":
				l.Static = true
			case "legacy":
				r.planner.eviction.v2 = false
			case "locked":
				s.lockUpdates = map[string]lockRevision{"main": {held: true}}
			case "sleep capable":
				l.SleepEnabled = true
			}
			r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}, arrived: now})
			a := r.reclaim(s, "org/model", now, false)
			if (a != nil && a.command == "delete_lane") != (scenario == "at budget") {
				t.Fatalf("unexpected full unload %+v", a)
			}
		})
	}
}

func TestDemandReclaimRequiresExecutableTarget(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	for _, scenario := range []string{"action", "cooldown", "reserved target", "unrelated reservation"} {
		t.Run(scenario, func(t *testing.T) {
			r, s, now := residentRegistry(t, residentFixture())
			r.coldApply = false
			a := r.reclaim(s, "org/model", now, false)
			if a == nil || a.targetCommand != "add_lane" || a.targetLane == "" {
				t.Fatal("expected a feasible load")
			}
			switch scenario {
			case "action":
				delete(s.actions, "add_lane")
			case "cooldown":
				r.coldCooldown = map[coldKey]time.Time{{7, "org/model"}: now.Add(time.Second)}
			case "reserved target":
				s.benchmark = &BenchmarkReservation{model: "other", lane: a.targetLane}
			case "unrelated reservation":
				s.benchmark = &BenchmarkReservation{model: "other", lane: "other"}
			}
			if got := r.reclaim(s, "org/model", now, false); (got != nil) != (scenario == "unrelated reservation") {
				t.Fatalf("unexpected placement %+v", got)
			}
		})
	}
}
