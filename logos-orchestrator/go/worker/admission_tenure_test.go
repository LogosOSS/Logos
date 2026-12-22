package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Signal after the first context check so cancellation can be ordered between
// entering admission and obtaining the registry mutex without sleeps.
type admissionCheck struct {
	context.Context
	once    sync.Once
	checked chan struct{}
}

func (c *admissionCheck) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func TestCancellationBeforeAdmissionLockDoesNotBook(t *testing.T) {
	r := peerFixture(t, "simple")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := &admissionCheck{Context: ctx, checked: make(chan struct{})}
	done := make(chan error, 1)
	r.mu.Lock()
	go func() {
		lease, err := r.AcquireWarm(observed, []int64{1}, "m", 1)
		if lease != nil {
			lease.Release()
			err = errors.New("canceled caller received a lease")
		}
		done <- err
	}()
	<-observed.checked
	cancel()
	r.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(r.warmRound) != 0 || len(r.sessions[1].bookedModels) != 0 {
		t.Fatal("cancellation consumed a scheduling turn")
	}
}

func TestBackloggedQueueCancellationAndReportBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := peerFixture(t, "simple")
		report := func(waiting int) {
			lanes := []any{map[string]any{"lane_id": "serve", "model": "m", "runtime_state": "loaded", "num_parallel": 4, "backend_metrics": map[string]any{"queue_waiting": waiting, "gpu_cache_usage_percent": 50}}}
			if err := r.receive(r.sessions[1], Frame{Type: "status", Runtime: coldRuntime(t, map[string]any{"lanes": lanes})}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		depth := func(want int) {
			t.Helper()
			if total, n := r.QueueDepth("m"); total != want || n != want {
				t.Fatalf("queue %d/%d, expected %d", total, n, want)
			}
		}
		report(1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() { _, err := r.AcquireWarm(ctx, []int64{1}, "m", 1); canceled <- err }()
		leases := make(chan *WarmLease, 3)
		for range 3 {
			go func() {
				lease, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 1)
				if err != nil {
					t.Error(err)
				}
				leases <- lease
			}()
		}
		synctest.Wait()
		depth(4)
		cancel()
		synctest.Wait()
		if !errors.Is(<-canceled, context.Canceled) {
			t.Fatal("cancelled waiter not released")
		}
		depth(3)
		report(1)
		depth(3)
		report(0)
		depth(1)
		first, second := <-leases, <-leases
		if err := r.receive(r.sessions[1], Frame{Type: "hello"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		depth(1)
		report(1)
		first.Release()
		synctest.Wait()
		depth(1)
		report(0)
		depth(0)
		second.Release()
		(<-leases).Release()
	})
}

func TestTenureStartsOnFirstServingReport(t *testing.T) {
	for _, intermediate := range []string{"direct", "cold", "draining", "marked"} {
		t.Run("startup_"+intermediate, func(t *testing.T) {
			t.Setenv("LOGOS_LANE_MIN_TENURE_S", "2.5")
			f := residentFixture()
			lane := f["lanes"].([]any)[0].(map[string]any)
			lane["runtime_state"] = "starting"
			r, s, now := residentRegistry(t, f)
			if intermediate != "direct" {
				lane["runtime_state"] = "loaded"
				switch intermediate {
				case "cold":
					lane["runtime_state"] = "cold"
				case "draining":
					lane["transition"] = "draining"
				case "marked":
					lane["cold_marked"] = true
				}
				s.Runtime = coldRuntime(t, f)
				s.residency.observe(s, now.Add(-time.Minute))
				delete(lane, "transition")
				delete(lane, "cold_marked")
			}
			lane["runtime_state"] = "loaded"
			s.Runtime = coldRuntime(t, f)
			s.residency.observe(s, now)
			if p := r.reclaim(s, "org/model", now.Add(2*time.Second), false); p != nil {
				t.Fatalf("startup consumed minimum tenure: %v", p)
			}
			s.residency.observe(s, now.Add(2*time.Second))
			if p := r.reclaim(s, "org/model", now.Add(2500*time.Millisecond), false); p == nil {
				t.Fatal("steady report reset tenure")
			}
		})
	}
}

func TestEligibleQueuedWaiterProtectsResidentUntilCancellation(t *testing.T) {
	// Under the original gate an eligible waiter vetoes even a reversible sleep.
	// With v2 an actual booking or engine activity must still veto it.
	t.Setenv("LOGOS_EVICTION_GATE_V2", "false")
	r, s, now := residentRegistry(t, residentFixture())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{8}})
	if p := r.reclaim(s, "org/model", now, false); p == nil {
		t.Fatal("unrelated provider blocked reclaim")
	}
	r.enqueueWarm("resident", &warmWaiter{ctx: ctx, providers: []int64{s.Provider}})
	if p := r.reclaim(s, "org/model", now, false); p != nil {
		t.Fatal("evicted a model with a live waiter")
	}
	cancel()
	if p := r.reclaim(s, "org/model", now, false); p == nil {
		t.Fatal("cancelled waiter still prevented reclaim")
	}
}

func TestOnlyReadySiblingsContributeToAdmissionBudget(t *testing.T) {
	for _, tc := range []struct {
		state       string
		usage, want int
	}{
		{"loaded", 0, 4}, {"running", 50, 2}, {"loaded", 99, 1},
		{"starting", 0, 0}, {"sleeping", 0, 0}, {"cold", 0, 0}, {"stopped", 0, 0}, {"error", 0, 0},
	} {
		r := peerFixture(t, "simple")
		lanes := []any{
			map[string]any{"lane_id": "busy", "model": "m", "runtime_state": "loaded", "num_parallel": 8, "backend_metrics": map[string]any{"queue_waiting": 1}},
			map[string]any{"lane_id": "other", "model": "m", "runtime_state": tc.state, "num_parallel": 4, "backend_metrics": map[string]any{"gpu_cache_usage_percent": tc.usage}},
		}
		r.sessions[1].warm.observe(coldRuntime(t, map[string]any{"lanes": lanes}))
		for i := range tc.want + 1 {
			lease := r.acquireWarmLocked([]int64{1}, "m", 1, 0, nil)
			if (lease != nil) != (i < tc.want) || lease != nil && lease.Lane != "other" {
				t.Fatalf("sibling %+v, index %d, lease %v", tc, i, lease)
			}
		}
	}
}
