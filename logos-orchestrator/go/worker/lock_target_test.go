package worker

import (
	"context"
	"testing"
)

func TestQueuedReclaimGuardsLockedWake(t *testing.T) {
	f := residentFixture()
	f["lanes"] = append(f["lanes"].([]any), lockedSleeper("target", "0"))
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "simple"
	s.mergeLock("target", lockRevision{14, true})
	if s.coldPlan("org/model") != nil {
		t.Fatal("scenario must require reclaim")
	}
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.command != "sleep_lane" || a.lane != "main" || a.targetCommand != "wake_lane" || a.targetLane != "target" {
		t.Fatalf("bad proposal %+v", a)
	}
	// A lock cannot originate reclaim without a waiter.
	w := r.warmQueue["org/model"]
	delete(r.warmQueue, "org/model")
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("speculative wake evicted an idle lane")
	}
	r.warmQueue["org/model"] = w
	victimAllowed := true
	store := wantedRestore{coldGuardsFunc: func(_ context.Context, _ int64, _, lane string, _ bool) (bool, error) {
		return lane == "main" && victimAllowed, nil
	}, permitted: make(chan bool, 1)}
	r.ColdGuards = store
	store.permitted <- true
	if !r.allowedResidency(t.Context(), s, a) {
		t.Fatal("warm lock prevented reclaim for the queued wake")
	}
	store.permitted <- false
	if r.allowedResidency(t.Context(), s, a) {
		t.Fatal("ignored durable refusal")
	}
	store.permitted <- true
	if ok, err := r.targetAllowed(t.Context(), s, a.target, a.targetLane, a.targetCommand); err != nil || !ok {
		t.Fatal("mismatched target and wake permissions", err)
	}
	s.residency.action = a
	s.mergeLock("main", lockRevision{20, true})
	if r.needResidency(s, a) {
		t.Fatal("victim protected during the final check")
	}
	s.mergeLock("main", lockRevision{21, false})
	s.residency.action = nil
	victimAllowed = false
	if r.allowedResidency(t.Context(), s, a) {
		t.Fatal("changed a locked victim")
	}
	victimAllowed = true
	changed := *a
	changed.targetCommand = "add_lane"
	store.permitted <- true
	if r.allowedResidency(t.Context(), s, &changed) {
		t.Fatal("loaded into locked lane")
	}
	s.mergeLock("*", lockRevision{2, true})
	if r.allowedResidency(t.Context(), s, a) {
		t.Fatal("ignored worker lock")
	}
}
