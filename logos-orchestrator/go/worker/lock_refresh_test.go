package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type lockRead struct {
	wantedRestore
	revisions map[string]lockRevision
	during    func()
	err       error
}

func (f *lockRead) captureLocked(context.Context, int64, []coldLane, map[string]time.Time) (*restoreWork, *lockSnapshot, error) {
	if f.during != nil {
		f.during()
	}
	return nil, &lockSnapshot{revisions: f.revisions}, f.err
}

func pushLockState(t *testing.T, r *Registry, lane string, revision int, held bool) {
	t.Helper()
	op := Operations{Registry: r, Secret: "ops"}
	req := httptest.NewRequest("POST", "/internal/lane_lock_changed", strings.NewReader(fmt.Sprintf(`{"provider_id":7,"lane_id":%q,"revision":%d,"locked":%t}`, lane, revision, held)))
	req.Header.Set("Authorization", "Bearer ops")
	w := httptest.NewRecorder()
	op.lockChanged(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestRefreshRecoversMissedUnlockForSimpleReplicas(t *testing.T) {
	f := simpleFixture()
	r, s, now := simpleRegistry(t, f)
	simpleReport(t, s, f, now)
	s.life = t.Context()
	store := &lockRead{}
	r.ColdGuards = store
	available := func() bool { return r.simpleOption(s, "resident", contention{seconds: 12}, now).plan != nil }
	if !available() {
		t.Fatal("missing initial capacity")
	}
	pushLockState(t, r, "*", 7, true)
	if available() {
		t.Fatal("ignored worker lock")
	}
	store.revisions = map[string]lockRevision{"*": {8, false}}
	r.reconcileLockedLanes(s)
	if !available() {
		t.Fatalf("missed unlock suppressed capacity: %+v", s.lockUpdates)
	}
	pushLockState(t, r, "*", 7, true)
	if !available() {
		t.Fatal("older push superseded committed unlock")
	}
	pushLockState(t, r, "*", 9, true)
	r.reconcileLockedLanes(s)
	if available() {
		t.Fatal("older read superseded a newer lock")
	}
}

func TestLockRefreshKeepsNewerPushAndLastGoodState(t *testing.T) {
	r, s, _ := simpleRegistry(t, simpleFixture())
	s.life = t.Context()
	store := &lockRead{revisions: map[string]lockRevision{"*": {8, true}, "lane": {4, false}}}
	r.ColdGuards = store
	pushLockState(t, r, "lane", 3, true)
	store.during = func() {
		if !r.mu.TryLock() {
			t.Fatal("registry mutex held during lock query")
		}
		r.mu.Unlock()
		pushLockState(t, r, "*", 9, false)
	}
	r.reconcileLockedLanes(s)
	if s.lockUpdates["*"] != (lockRevision{9, false}) || s.lockUpdates["lane"] != (lockRevision{4, false}) {
		t.Fatalf("lost update: %+v", s.lockUpdates)
	}
	store.during = nil
	store.err = errors.New("read failed")
	store.revisions["*"] = lockRevision{10, true}
	r.reconcileLockedLanes(s)
	if s.lockUpdates["*"] != (lockRevision{9, false}) {
		t.Fatal("published partial result after a read failure")
	}
	store.err = nil
	r.reconcileLockedLanes(s)
	if s.lockUpdates["*"] != (lockRevision{10, true}) {
		t.Fatal("missed newly committed lock")
	}
}

func TestFirstLockReadFailureKeepsNewLoadsBlockedUntilRetry(t *testing.T) {
	r, s, _ := residentRegistry(t, parallelLoadFixture())
	s.restorePending = true
	s.life = t.Context()
	store := &lockRead{err: errors.New("temporarily unavailable")}
	r.ColdGuards = store
	r.reconcileLockedLanes(s)
	if !s.restorePending || s.requestPlan("resident") != nil || manualPlan(s, "resident", 0) != nil {
		t.Fatal("scheduler spent capacity without a lock snapshot")
	}
	store.err = nil
	r.reconcileLockedLanes(s)
	if s.restorePending || s.requestPlan("resident") == nil || manualPlan(s, "resident", 0) == nil {
		t.Fatal("a successful retry did not release unreserved capacity")
	}
}
