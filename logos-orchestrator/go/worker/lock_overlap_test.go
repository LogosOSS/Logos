package worker

import (
	"context"
	"maps"
	"testing"
	"testing/synctest"
	"time"
)

// Each capture waits for its own reply so the test can finish reads out of order.
type delayedLockReads struct {
	wantedRestore
	pending chan chan map[string]lockRevision
}

func (d delayedLockReads) captureLocked(ctx context.Context, _ int64, _ []coldLane, _ map[string]time.Time) (*restoreWork, *lockSnapshot, error) {
	reply := make(chan map[string]lockRevision)
	select {
	case d.pending <- reply:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	select {
	case result := <-reply:
		return nil, &lockSnapshot{revisions: result}, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func TestLockReadsMergePerLaneWhenTheFirstResultArrivesLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := simpleRegistry(t, simpleFixture())
		s.life = t.Context()
		db := delayedLockReads{pending: make(chan chan map[string]lockRevision)}
		r.ColdGuards = db
		go r.reconcileLockedLanes(s)
		older := <-db.pending
		go r.reconcileLockedLanes(s)
		newer := <-db.pending
		newer <- map[string]lockRevision{"first": {4, false}, "second": {8, true}}
		synctest.Wait()
		if got := s.lockUpdates["first"]; got != (lockRevision{4, false}) {
			t.Fatalf("unlock hidden while the older read was blocked: %+v", got)
		}
		pushLockState(t, r, "second", 9, false)
		older <- map[string]lockRevision{"first": {3, true}, "second": {7, true}, "third": {1, true}}
		synctest.Wait()
		want := map[string]lockRevision{"first": {4, false}, "second": {9, false}, "third": {1, true}}
		if !maps.Equal(s.lockUpdates, want) {
			t.Fatalf("after the delayed read: got %+v, want %+v", s.lockUpdates, want)
		}
	})
}

func TestLockReadTimeoutPreservesPushAndAllowsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := simpleRegistry(t, simpleFixture())
		s.life = t.Context()
		db := delayedLockReads{pending: make(chan chan map[string]lockRevision)}
		r.ColdGuards = db
		start := time.Now()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			r.reconcileLockedLanes(s)
		}()
		<-db.pending
		pushLockState(t, r, "*", 3, true)
		if time.Since(start) != 0 || s.lockUpdates["*"] != (lockRevision{3, true}) {
			t.Fatal("push blocked by the pending read")
		}
		<-finished
		if elapsed := time.Since(start); elapsed != 5*time.Second {
			t.Fatalf("unexpected lock query timeout %v", elapsed)
		}
		if s.lockUpdates["*"] != (lockRevision{3, true}) {
			t.Fatal("read timeout discarded the last update")
		}
		go r.reconcileLockedLanes(s)
		reply := <-db.pending
		reply <- map[string]lockRevision{"*": {4, false}}
		synctest.Wait()
		if s.lockUpdates["*"] != (lockRevision{4, false}) {
			t.Fatal("committed unlock did not take effect after timeout")
		}
	})
}
