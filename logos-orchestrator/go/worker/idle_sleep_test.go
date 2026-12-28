package worker

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

func idleFixture(t *testing.T, sleeping bool) (*Registry, *session, time.Time) {
	t.Helper()
	f := residentFixture()
	lanes := f["lanes"].([]any)
	if sleeping {
		l := lanes[0].(map[string]any)
		l["sleep_state"], l["runtime_state"] = "sleeping", "sleeping"
	}
	f["lanes"] = append(lanes,
		map[string]any{"lane_id": "replica", "model": "resident", "runtime_state": "loaded", "sleep_state": "awake"},
		map[string]any{"lane_id": "side", "model": "other", "runtime_state": "loaded", "sleep_state": "unsupported"})
	r, s, now := residentRegistry(t, f)
	r.planner.idle = 5 * time.Second
	return r, s, now
}

func TestIdleSleepThresholdsAndWake(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 30 * time.Minute, "invalid": 30 * time.Minute, "600": 10 * time.Minute, "0.25": 250 * time.Millisecond, "0": 0} {
		t.Setenv("LOGOS_IDLE_SLEEP_L1_S", raw)
		r, s, now := idleFixture(t, false)
		r.planner = newResidencyPolicy()
		age := s.residency.ages["main"]
		age.lastUse = now
		if raw == "" && r.idleSleep(s, now.Add(5*time.Minute)) != nil {
			t.Error("slept at five minutes")
		}
		if want > 0 && r.idleSleep(s, now.Add(want-time.Nanosecond)) != nil {
			t.Errorf("%q: slept too early", raw)
		}
		if a := r.idleSleep(s, now.Add(want)); a == nil || a.level != 1 {
			t.Errorf("%q: expected L1 at %s, got %v", raw, want, a)
		}
	}
	r, s, now := idleFixture(t, true)
	age := s.residency.ages["main"]
	age.sleepSince = now
	at := now.Add(24 * time.Hour)
	if r.idleSleep(s, at.Add(-time.Nanosecond)) != nil {
		t.Fatal("deepened before 24h")
	}
	if a := r.idleSleep(s, at); a == nil || a.level != 2 {
		t.Fatal("missing L2")
	}
	age.level = 2
	if r.idleSleep(s, at) != nil {
		t.Fatal("repeated L2")
	}
	s.Runtime["lanes"] = json.RawMessage(`[{"lane_id":"main","model":"resident","runtime_state":"running","sleep_state":"awake","sleep_mode_enabled":true},{"lane_id":"side","model":"other","runtime_state":"loaded"}]`)
	s.residency.observe(s, at)
	if !age.sleepSince.IsZero() || age.level != 0 || !age.lastUse.Equal(at) || r.idleSleep(s, at) != nil {
		t.Fatal("wake retained idle history")
	}
}

func TestIdleSleepTracksCompletionAcrossLocalReplicas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, now := idleFixture(t, false)
		_, other, _ := idleFixture(t, false)
		other.Provider = 8
		r.sessions[8] = other
		before := r.idleSleep(s, now)
		if before == nil {
			t.Fatal("missing idle proposal")
		}
		s.residency.action = before
		lease := r.acquireWarmLocked([]int64{7}, "resident", 1, 0, nil)
		if lease == nil {
			t.Fatal("missing lease")
		}
		if !s.residency.ages["main"].lastUse.Equal(now) || !s.residency.ages["replica"].lastUse.Equal(now) {
			t.Error("booking did not reset local model idle time")
		}
		time.Sleep(6 * time.Second)
		lease.Release()
		finished := time.Now()
		for _, id := range []string{"main", "replica"} {
			if got := s.residency.ages[id].lastUse; !got.Equal(finished) {
				t.Errorf("%s idle since %v, want completion %v", id, got, finished)
			}
		}
		if r.needResidency(s, before) {
			t.Error("sleep proposal survived an intervening request")
		}
		s.residency.action = nil
		s.residency.recordUse("main", now)
		if r.idleSleep(s, finished.Add(4*time.Second)) != nil {
			t.Error("stale event moved idle clock backwards")
		}
		if r.idleSleep(s, finished.Add(5*time.Second)) == nil {
			t.Error("full idle interval ignored")
		}
		if r.idleSleep(other, finished) == nil || !s.residency.ages["side"].lastUse.Before(now) {
			t.Error("activity escaped its worker or model")
		}
	})
}

func TestIdleSleepRechecksBothLevels(t *testing.T) {
	for _, sleeping := range []bool{false, true} {
		for _, reason := range []string{"sibling active", "sibling queue", "sibling booking", "sibling running", "lane lock", "worker lock", "queue", "booking", "active", "running", "waiting", "benchmark", "missing", "error", "stopped", "cold"} {
			r, s, now := idleFixture(t, sleeping)
			if sleeping {
				s.residency.ages["main"].sleepSince = now.Add(-24 * time.Hour)
			}
			a := r.idleSleep(s, now)
			if a == nil {
				t.Fatal("missing idle proposal")
			}
			s.residency.action = a
			ctx, cancel := context.WithCancel(t.Context())
			switch reason {
			case "sibling booking":
				s.warm.active["replica"] = 1
			case "sibling running":
				s.residency.rows[1].Backend.Running = json.RawMessage("1")
			case "sibling active":
				s.residency.rows[1].Active = json.RawMessage("1")
			case "sibling queue":
				s.residency.rows[1].Backend.Waiting = json.RawMessage("1")
			case "lane lock":
				s.lockUpdates = map[string]lockRevision{"main": {held: true}}
			case "worker lock":
				s.lockUpdates = map[string]lockRevision{"*": {held: true}}
			case "queue":
				r.enqueueWarm("resident", &warmWaiter{ctx: ctx, providers: []int64{7}})
			case "active":
				s.residency.rows[0].Active = json.RawMessage("1")
			case "running":
				s.residency.rows[0].Backend.Running = json.RawMessage("1")
			case "waiting":
				s.residency.rows[0].Backend.Waiting = json.RawMessage("1")
			case "benchmark":
				r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "resident"})
			case "missing":
				s.residency.rows = nil
			case "booking":
				s.warm.active["main"] = 1
			default:
				s.residency.rows[0].State = reason
			}
			if r.idleSleep(s, now) != nil || r.needResidency(s, a) {
				t.Errorf("sleeping=%v: stale proposal accepted for %s", sleeping, reason)
			}
			cancel()
			if reason == "queue" && r.idleSleep(s, now) == nil {
				t.Fatal("canceled waiter suppressed sleep")
			}
		}
	}
}

func TestIdleSleepHostMemory(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		level                           int
		free, live, residual, transient float64
		want                            bool
	}{
		{"residual dominates", 1, 30000, 0, 40000, 2000, false},
		{"L2 peak dominates", 2, 10000, 0, 1000, 60000, false},
		{"ample space", 1, 200000, 0, 40000, 2000, true},
		{"missing residual", 1, 30000, 0, 0, 2000, true},
		{"existing footprint", 1, 50000, 70000, 8000, 2000, true},
		{"incremental relocation", 1, 30000, 5000, 40000, 2000, false},
		{"exact margin", 1, 39096, 5000, 40000, 2000, true},
		{"below margin", 1, 39095, 5000, 40000, 2000, false},
	} {
		f := residentFixture()
		f["host_memory"] = map[string]any{"source": "proc-meminfo", "available_mb": tc.free}
		_, s, _ := residentRegistry(t, f)
		p := coldProfile{HostResidual: tc.residual}
		if tc.level == 1 {
			p.SleepL1 = &tc.transient
		} else {
			p.SleepL2 = &tc.transient
		}
		s.residency.profiles["resident"] = p
		l := s.residency.rows[0]
		l.Host = tc.live
		if canSleep(s, l, tc.level) != tc.want {
			t.Errorf("%s: wanted sleep permission %v", tc.name, tc.want)
		}
	}
}

func TestQueuedDemandRestartsIdleIntervalEvenAfterCancellation(t *testing.T) {
	r, s, now := idleFixture(t, false)
	r.planner.mode = "simple"
	r.planner.replicate = false
	r.warmQueue = nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.enqueueWarm("resident", &warmWaiter{ctx: ctx, providers: []int64{s.Provider}})
	r.residencyCycle(s, now)
	cancel()
	if got := r.idleSleep(s, now.Add(r.planner.idle-time.Nanosecond)); got != nil {
		t.Fatal("canceled queue entry did not restart the idle interval")
	}
	if got := r.idleSleep(s, now.Add(r.planner.idle)); got == nil || got.level != 1 {
		t.Fatal("idle sleep did not resume after cancellation")
	}
}
