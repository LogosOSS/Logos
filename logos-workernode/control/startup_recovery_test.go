package main

import (
	"net/http"
	"syscall"
	"testing"
	"time"
)

func TestRecoveryLeavesSlowLaneStartupToReadinessProbe(t *testing.T) {
	e, config := newTestLaneEngine(t)
	t.Setenv("LOGOS_STUCK_DURATION_SECONDS", "180")
	var original *managedLane
	mockLaneStatus(t, func(req *http.Request) (int, string, error) {
		if req.URL.Path != "/health" {
			return 0, "", syscall.ECONNREFUSED
		}
		if original == nil {
			e.mu.Lock()
			original = e.lanes[config.LaneID()]
			e.mu.Unlock()
			// While the first readiness request is pending, the metrics and
			// sleep endpoints are unavailable for longer than the stall grace.
			for range 3 {
				e.observeLanes(t.Context())
			}
			e.recoverLanes(t.Context(), time.Now().Add(4*time.Minute))
		}
		return http.StatusOK, "", nil
	})
	if _, err := e.add(t.Context(), config, false); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if original == nil || e.lanes[config.LaneID()] != original || original.state != "loaded" || original.recoveryAttempts != 0 {
		t.Fatal("the original lane must finish loading without a restart")
	}
}
