package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEngineReadinessRequiresOKWhileWakeAllowsAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	if _, err := localGet(t.Context(), port, http.MethodGet, "/health", time.Second); err == nil {
		t.Error("HTTP 202 does not prove vLLM is ready")
	}
	if _, err := localGet(t.Context(), port, http.MethodPost, "/wake_up", time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestWakeCUDAOOMStopsChildBeforeReleasingLane(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		oom           bool
	}{
		{"CUDA", "CUDA Error: out of memory at cumem_allocator.cpp", true},
		{"allocator", "out of memory (cumem_allocator)", true},
		{"ordinary", "HTTP request failed", false},
		{"host pressure", "out of memory", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := newTestLaneEngine(t)
			t.Setenv("LOGOS_TEST_WAKE_FAILURE", tc.message)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if _, err := e.add(ctx, c, false); err != nil {
				t.Fatal(err)
			}
			id := c.LaneID()
			if _, err := e.sleepWake(ctx, id, false, nil); err != nil {
				t.Fatal(err)
			}
			e.mu.Lock()
			child := e.lanes[id]
			e.mu.Unlock()
			_, err := e.sleepWake(ctx, id, true, nil)
			if err == nil {
				t.Fatal("failed wake succeeded")
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if !tc.oom {
				if e.lanes[id] != child || child.transition != "" || child.sleeping != "sleeping" {
					t.Fatal("transient error discarded a sleeping lane")
				}
				return
			}
			if !strings.Contains(err.Error(), "wake failed with CUDA OOM") || e.lanes[id] != nil || len(e.order) != 0 {
				t.Fatalf("CUDA OOM did not detach the lane: %v", err)
			}
			select {
			case <-child.done:
			default:
				t.Fatal("released the port before the child exited")
			}
			if e.events[len(e.events)-1]["event"] != "wake_oom" {
				t.Fatal(e.events)
			}
			if port, err := e.reservePortLocked(); err != nil || port != child.port {
				t.Fatalf("port unavailable: %v", err)
			}
		})
	}
}

func TestPinnedLoadWaitsForBusyGPUAndHonorsCancellation(t *testing.T) {
	for _, tc := range []struct{ name, state, transition string }{
		{"prior launch", "starting", ""},
		{"prior wake", "loaded", "waking"},
		{"prior stop", "loaded", "stopping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, c := newTestLaneEngine(t)
			e.gpu = simulatedInventory(t)
			c.GPUs = "0"
			id := "other"
			other := c
			other.ID = &id
			e.lanes[id] = &managedLane{config: other, state: tc.state, transition: tc.transition}
			ctx, cancel := context.WithTimeout(t.Context(), 70*time.Millisecond)
			defer cancel()
			if _, err := e.add(ctx, c, false); err != context.DeadlineExceeded {
				t.Fatalf("expected a cancellable wait for GPU 0, got %v", err)
			}
			if _, ok := e.lanes[c.LaneID()]; ok || e.revision != 0 {
				t.Fatal("cancelled load acquired a lane")
			}
		})
	}
}

func TestCalibrationSkipsGPUsInTransition(t *testing.T) {
	e, c := newTestLaneEngine(t)
	e.gpu = simulatedInventory(t)
	c.GPUs = "1"
	e.lanes[c.LaneID()] = &managedLane{config: c, state: "starting"}
	selected, err := e.acquireCalibrationSlice(t.Context(), nil)
	if err != nil || len(selected) != 2 || selected[0] != 0 || selected[1] != 2 {
		t.Fatalf("expected GPUs 0,2 while GPU 1 is starting, got %v, %v", selected, err)
	}
	e.releaseCalibrationSlice()
	if _, err := e.acquireCalibrationSlice(t.Context(), []int{1}); err == nil {
		t.Fatal("displaced an active launch")
	}
	if e.reserved != nil {
		t.Fatal("failed reservation kept a GPU")
	}
}

func TestEngineReadinessTimeoutConfiguration(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"", 15 * time.Minute}, {"invalid", 15 * time.Minute}, {"1", time.Minute}, {"0", time.Minute}, {" 1800 ", 30 * time.Minute},
	} {
		t.Setenv("LOGOS_VLLM_READY_TIMEOUT_S", tc.raw)
		if got := readyTimeout(); got != tc.want {
			t.Fatalf("%q: got %s, want %s", tc.raw, got, tc.want)
		}
	}
}

func TestUnloadAndWakeWaitForConflictingLaunches(t *testing.T) {
	for _, op := range []string{"remove", "wake", "disjoint removal"} {
		t.Run(op, func(t *testing.T) {
			e, c := newTestLaneEngine(t)
			e.gpu = simulatedInventory(t)
			c.GPUs = "0"
			e.lanes[c.LaneID()] = &managedLane{config: c, state: "loaded", sleeping: "sleeping"}
			id := "booting"
			other := c
			other.ID = &id
			if op == "disjoint removal" {
				other.GPUs = "1"
			}
			e.lanes[id] = &managedLane{config: other, state: "starting"}
			ctx, cancel := context.WithTimeout(t.Context(), 70*time.Millisecond)
			defer cancel()
			var err error
			if op == "wake" {
				_, err = e.sleepWake(ctx, c.LaneID(), true, nil)
			} else {
				err = e.remove(ctx, c.LaneID(), c.Model)
			}
			if op == "disjoint removal" {
				if err != nil || e.lanes[c.LaneID()] != nil {
					t.Fatalf("unrelated GPU blocked removal: %v", err)
				}
			} else if err != context.DeadlineExceeded || e.lanes[c.LaneID()] == nil || e.lanes[c.LaneID()].transition != "" {
				t.Fatalf("operation interfered with active launch: %v", err)
			}
		})
	}
}

func TestLaunchResumesWhenTheOtherLaneFinishes(t *testing.T) {
	e, c := newTestLaneEngine(t)
	e.gpu = simulatedInventory(t)
	c.GPUs = "0"
	id := "other"
	other := c
	other.ID = &id
	e.lanes[id] = &managedLane{config: other, state: "starting"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { _, err := e.add(ctx, c, false); finished <- err }()
	select {
	case err := <-finished:
		t.Fatalf("returned while GPU was busy: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	e.mu.Lock()
	e.lanes[id].state = "loaded"
	e.changedLocked()
	e.mu.Unlock()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
