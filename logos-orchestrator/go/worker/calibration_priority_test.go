package worker

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPendingCalibrationPreservesWindowAndGuards(t *testing.T) {
	t.Setenv("LOGOS_CALIB_ENABLED", "true")
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 7, HasStatus: true, Heartbeat: time.Now(), Configured: []string{"needs-calibration"}}, actions: map[string]bool{"start_calibration_session": true, "stop_calibration_session": true, "get_calibration_status": true}}
	s.warm.healthy = true
	s.cold = &coldProposal{}
	r.sessions[7] = s
	allowed := true
	var problem error
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return allowed, problem })
	check := func(inWindow, want bool) {
		t.Helper()
		got, err := r.PendingCalibration(t.Context(), inWindow)
		if err != nil || got != want {
			t.Fatalf("expected pending=%t, got %t, %v", want, got, err)
		}
	}
	check(false, false)
	check(true, true)
	if r.calibrationWindow.inside || r.calibrationWindow.attempted != nil || s.calibrating {
		t.Fatal("admission check dispatched calibration")
	}
	r.calibrationWindow = calibrationWindow{inside: true, attempted: map[int64]bool{7: true}}
	check(true, false)
	r.calibrationWindow.inside = false
	check(true, true)
	allowed = false
	check(true, false)
	problem = errors.New("guard unavailable")
	if _, err := r.PendingCalibration(t.Context(), true); !errors.Is(err, problem) {
		t.Fatal(err)
	}
	allowed, problem = true, nil
	s.actions["get_calibration_status"] = false
	check(true, false)
	s.actions["get_calibration_status"] = true
	s.warm.healthy = false
	check(true, false)
	s.warm.healthy = true
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	check(true, false)
}
