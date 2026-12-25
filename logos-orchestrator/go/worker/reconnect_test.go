package worker

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

func TestReconnectWindowsAreSharedAndProviderScoped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		check := func(targets []WorkerModel, timeout, elapsed time.Duration) {
			t.Helper()
			start := time.Now()
			if r.WaitForConnection(t.Context(), targets, timeout, false) || time.Since(start) != elapsed {
				t.Fatalf("targets %v waited %s, expected %s", targets, time.Since(start), elapsed)
			}
		}
		first := []WorkerModel{{1, "m"}}
		check(nil, 0, 0)
		check(first, 5*time.Second, 5*time.Second)
		time.Sleep(85 * time.Second)
		check(first, 0, 30*time.Second)
		check(first, 0, 0)
		drop := func(id int64) {
			t.Helper()
			s := &session{Snapshot: Snapshot{Provider: id}}
			r.sessions[id] = s
			r.disconnectLocked(s)
		}
		drop(1)
		check([]WorkerModel{{2, "m"}}, 0, 0)
		time.Sleep(time.Minute)
		drop(2)
		check(first, 0, time.Minute)
		check([]WorkerModel{{1, "m"}, {2, "m"}}, 0, time.Minute)
		check(first, 0, 0)
	})
}

func TestReconnectDoesNotExtendAnExistingWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan bool, 1)
		go func() { done <- r.WaitForConnection(ctx, []WorkerModel{{1, "m"}}, 0, false) }()
		synctest.Wait()
		cancel()
		if <-done || time.Since(start) != 0 {
			t.Fatal("cancellation did not stop the wait")
		}
		go func() {
			time.Sleep(time.Minute)
			r.mu.Lock()
			defer r.mu.Unlock()
			s := &session{Snapshot: Snapshot{Provider: 1}}
			r.sessions[1] = s
			r.disconnectLocked(s)
		}()
		if r.WaitForConnection(t.Context(), []WorkerModel{{1, "m"}}, 0, false) || time.Since(start) != 2*time.Minute {
			t.Fatal("later drop extended the original deadline")
		}
	})
}

func TestReconnectIgnoresDetachOfReplacedSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		time.Sleep(3 * time.Minute)
		current := &session{Snapshot: Snapshot{Provider: 1, Heartbeat: time.Now(), Capabilities: []string{"active"}}}
		r.sessions[1] = current
		r.disconnectLocked(&session{Snapshot: Snapshot{Provider: 1}})
		start := time.Now()
		if !r.WaitForConnection(t.Context(), []WorkerModel{{1, "active"}}, 0, false) ||
			r.WaitForConnection(t.Context(), []WorkerModel{{1, "other"}}, 0, false) || time.Since(start) != 0 {
			t.Fatal("late detach removed the current worker or opened a new window")
		}
	})
}

func TestReconnectUsesCapabilitiesAndLeavesCapacityQueueIntact(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(10 * time.Minute)
		targets := []WorkerModel{{1, "m"}}
		wait := func(needStatus bool) <-chan bool {
			done := make(chan bool, 1)
			go func() { done <- r.WaitForConnection(t.Context(), targets, 0, needStatus) }()
			synctest.Wait()
			return done
		}
		named, automatic := wait(false), wait(true)
		s, err := r.attach(t.Context(), nil, Admission{Provider: 1, Capabilities: []string{"other"}})
		if err != nil {
			t.Fatal(err)
		}
		defer s.stop(nil)
		synctest.Wait()
		if len(named) != 0 || len(automatic) != 0 {
			t.Fatal("unrelated model satisfied a reconnect")
		}
		if err := r.receive(s, Frame{Type: "hello", Capabilities: []string{"m"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(named) != 1 || !<-named || len(automatic) != 0 {
			t.Fatal("named inference requires capabilities, automatic selection also needs status")
		}
		status := func(lanes string) {
			t.Helper()
			if err := r.receive(s, Frame{Type: "status", Runtime: map[string]json.RawMessage{"lanes": json.RawMessage(lanes)}}); err != nil {
				t.Fatal(err)
			}
		}
		status(`[{"lane_id":"a","model":"m","runtime_state":"loaded","backend_metrics":{"queue_waiting":1}}]`)
		if !<-automatic {
			t.Fatal("a busy lane still belongs to a connected worker")
		}
		result := make(chan *WarmLease, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		go func() {
			lease, _ := r.AcquireWarm(ctx, []int64{1}, "m", 1)
			result <- lease
		}()
		time.Sleep(3 * time.Minute)
		if len(result) != 0 || !r.WaitForConnection(ctx, targets, 0, false) {
			t.Fatal("startup timeout interrupted a capacity wait")
		}
		status(`[{"lane_id":"a","model":"m","runtime_state":"loaded"}]`)
		lease := <-result
		if lease == nil || lease.Provider != 1 {
			t.Fatal("queued request did not dispatch after capacity returned")
		}
		lease.Release()
	})
}
