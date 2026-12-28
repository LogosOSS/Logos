package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Each capture receives its own completion channel so that the later
// snapshot can finish first without depending on goroutine timing.
type overlappingLocks struct {
	wantedRestore
	reads chan chan map[string]lockRevision
}

func (f *overlappingLocks) captureLocked(
	ctx context.Context, _ int64, _ []coldLane, _ map[string]time.Time,
) (*restoreWork, *lockSnapshot, error) {
	result := make(chan map[string]lockRevision, 1)
	select {
	case f.reads <- result:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	select {
	case rows := <-result:
		return nil, &lockSnapshot{revisions: rows}, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func TestOverlappingLockSnapshotsKeepNewerRevisionsPerLane(t *testing.T) {
	for _, push := range []bool{false, true} {
		name := "two snapshots"
		if push {
			name = "interleaved push"
		}
		t.Run(name, func(t *testing.T) {
			r, s, _ := simpleRegistry(t, simpleFixture())
			s.life = t.Context()
			store := &overlappingLocks{reads: make(chan chan map[string]lockRevision)}
			r.ColdGuards = store
			start := func() func(map[string]lockRevision) {
				t.Helper()
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.reconcileLockedLanes(s)
				}()
				select {
				case result := <-store.reads:
					return func(rows map[string]lockRevision) { result <- rows; <-done }
				case <-done:
					t.Fatal("capture returned before reading locks")
					return nil
				}
			}
			first := start()
			// The slow read must leave the registry available for both a
			// status read and the handler delivering a committed change.
			if _, err := r.Snapshot(s.Provider); err != nil {
				t.Fatal(err)
			}
			if push {
				pushLockState(t, r, "*", 3, true)
				if s.lockUpdates["*"] != (lockRevision{3, true}) {
					t.Fatal("push was not visible immediately")
				}
			}
			second := start()
			second(map[string]lockRevision{"*": {2, false}, "lane": {5, true}})
			first(map[string]lockRevision{"*": {1, true}, "lane": {4, false}})
			want := lockRevision{2, false}
			if push {
				want = lockRevision{3, true}
			}
			if s.lockUpdates["*"] != want || s.lockUpdates["lane"] != (lockRevision{5, true}) {
				t.Fatalf("older response replaced newer lock state: %+v", s.lockUpdates)
			}
			pushLockState(t, r, "lane", 6, false)
			final := start()
			final(map[string]lockRevision{"*": {7, true}, "lane": {8, true}})
			if s.lockUpdates["*"] != (lockRevision{7, true}) || s.lockUpdates["lane"] != (lockRevision{8, true}) {
				t.Fatal("obsolete push replayed onto a newer snapshot")
			}
		})
	}
}

func TestLockReadsFollowPlannerClockAndRetryAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := simpleRegistry(t, simpleFixture())
		r.planner.replicate = false
		r.planner.cycle = 10 * time.Second
		delete(s.actions, "sleep_lane")
		var cancel context.CancelFunc
		s.life, cancel = context.WithCancel(t.Context())
		defer cancel()
		var reads atomic.Int32
		store := &lockRead{revisions: map[string]lockRevision{"*": {1, true}}}
		store.during = func() {
			switch reads.Add(1) {
			case 2:
				store.revisions["*"] = lockRevision{2, false}
				store.err = errors.New("lock store unavailable")
			case 3:
				store.err = nil
			}
		}
		r.ColdGuards = store
		go r.residencyLoop(s)
		synctest.Wait()
		tick := func(wantReads int, want lockRevision) {
			t.Helper()
			time.Sleep(r.planner.cycle)
			synctest.Wait()
			r.mu.Lock()
			got := s.lockUpdates["*"]
			r.mu.Unlock()
			if int(reads.Load()) != wantReads || got != want {
				t.Fatalf("read count %d and value %+v", reads.Load(), got)
			}
		}
		tick(1, lockRevision{1, true})
		for range 5 {
			if _, err := r.Snapshot(s.Provider); err != nil {
				t.Fatal(err)
			}
		}
		if reads.Load() != 1 {
			t.Fatal("snapshot reads issued extra lock queries")
		}
		tick(2, lockRevision{1, true})
		tick(3, lockRevision{2, false})
	})
}
