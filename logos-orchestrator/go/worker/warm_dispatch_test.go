package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// Each eligibility check reads the request's benchmark reservation under r.mu.
type observedBooking struct {
	context.Context
	onCheck func()
}

func (c observedBooking) Value(key any) any {
	if _, ok := key.(benchmarkGuardKey); ok {
		c.onCheck()
	}
	return c.Context.Value(key)
}

func TestCancellationDuringWarmDispatchRemovesLastWaiter(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := observedBooking{ctx, func() {
		// Interrupt after dispatch has checked ctx.Err, with no later worker updates.
		if len(r.warmQueue["m"]) != 0 {
			cancel()
		}
	}}
	lease, err := r.AcquireWarm(req, []int64{1}, "m", 1)
	if lease != nil || !errors.Is(err, context.Canceled) || len(r.warmQueue) != 0 {
		t.Fatalf("lease=%v err=%v stranded waiters=%d", lease, err, len(r.warmQueue["m"]))
	}
}

func TestWarmDispatchScansBlockedQueueOncePerChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		s := &session{Snapshot: Snapshot{Provider: 1, Heartbeat: time.Now(), HasStatus: true}}
		s.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"serve","model":"m","runtime_state":"loaded"}]`)})
		r.sessions[1] = s
		active, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 1)
		if err != nil {
			t.Fatal(err)
		}
		const depth = 32
		granted := make(chan int, depth)
		checks := 0
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := observedBooking{ctx, func() { checks++ }}
		for i := range depth {
			go func() {
				lease, err := r.AcquireWarm(req, []int64{1}, "m", 1)
				if err == nil {
					granted <- i
					lease.Release()
				}
			}()
			synctest.Wait()
		}
		if len(r.warmQueue["m"]) != depth {
			t.Fatal("expected blocked queue")
		}
		checks = 0
		r.mu.Lock()
		r.wakeScheduler()
		r.mu.Unlock()
		synctest.Wait()
		if checks != depth {
			t.Errorf("%d eligibility checks for %d waiters on one status update", checks, depth)
		}
		active.Release()
		synctest.Wait()
		if len(granted) != depth || len(r.warmQueue) != 0 || len(s.bookedModels) != 0 {
			t.Fatal("incomplete drain")
		}
		for want := range depth {
			if got := <-granted; got != want {
				t.Fatalf("out of order grant %d, want %d", got, want)
			}
		}
	})
}

// A high priority request pinned to a different peer must neither take
// this slot nor prevent a lower priority request from using it.
func TestSharedQueueOrdersEligibleRequestsOnly(t *testing.T) {
	r := peerFixture(t, "simple")
	r.sessions[1].warm.lanes[0].step = 1
	other := r.sessions[2].warm.lanes
	r.sessions[2].warm.lanes = nil
	enqueue := func(value, role int, providers ...int64) *warmWaiter {
		w := &warmWaiter{ctx: t.Context(), providers: providers, priority: QueuePriority{Value: value, Role: role}}
		r.enqueueWarm("m", w)
		return w
	}
	pinned := enqueue(10, 2, 2)
	low := enqueue(1, 2, 1)
	internal := enqueue(5, 0, 1)
	admin := enqueue(5, 1, 1, 2)
	app := enqueue(5, 2, 1)
	exact := enqueue(7, 0, 2, 1)
	high := enqueue(10, 0, 1, 2)
	for i, w := range []*warmWaiter{high, exact, app, admin, internal, low} {
		r.dispatchWarm("m")
		if w.lease == nil || w.lease.Provider != 1 || pinned.lease != nil {
			t.Fatalf("unexpected grant at position %d", i)
		}
		w.lease.Release()
	}
	if total, model := r.QueueDepth("m"); total != 1 || model != 1 {
		t.Fatal("lost pinned waiter")
	}
	r.sessions[2].warm.lanes = other
	r.dispatchWarm("m")
	if pinned.lease == nil || pinned.lease.Provider != 2 {
		t.Fatal("pinned request did not reach its peer")
	}
	pinned.lease.Release()
}

func TestColdTenureEndsAtDispatch(t *testing.T) {
	r := peerFixture(t, "demand")
	r.planner.tenure = time.Second
	r.planner.coldTenure = time.Minute
	w := &warmWaiter{ctx: t.Context(), providers: []int64{1, 2}, peers: PeerRouting{QueueEstimates: map[int64]Readiness{1: {Tier: "cold", Seconds: 1}, 2: {Tier: "cold", Seconds: 2}}}}
	r.enqueueWarm("m", w)
	for _, id := range w.providers {
		if r.laneTenure(id, "m") != time.Minute {
			t.Fatalf("no protection on eligible peer %d", id)
		}
	}
	r.dispatchWarm("m")
	if w.lease == nil {
		t.Fatal("no grant")
	}
	defer w.lease.Release()
	for _, id := range w.providers {
		if r.laneTenure(id, "m") != time.Second {
			t.Fatalf("stale protection on peer %d", id)
		}
	}
}
