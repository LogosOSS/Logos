package worker

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestCalibrationEligibilityPreservesMetalCapacityFloorsAndKVEnvelope(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 7, Configured: []string{"fresh", "missing", "narrow", "unsupported", "estimated"}, Runtime: map[string]json.RawMessage{
		"devices":        json.RawMessage(`{"mode":"metal","total_memory_mb":5000}`),
		"model_profiles": json.RawMessage(`{"fresh":{"residency_source":"calibrated"},"narrow":{"residency_source":"calibrated","max_kv_cache_mb":12,"min_kv_cache_mb":12},"unsupported":{"calibration_unsupported":true,"calibration_unsupported_reason":"missing weights"},"estimated":{"metal_capacity_floor_mb":6000}}`),
	}}}
	r.sessions[7] = s
	i := r.calibrationInfoLocked(s)
	if !slices.Equal(i.needing, []string{"missing", "narrow", "estimated"}) || !slices.Equal(i.skip, []string{"estimated"}) || i.whyNot("unsupported") != "Calibration is not supported for unsupported: missing weights" || i.whyNot("missing") != "" {
		t.Fatalf("%+v", i)
	}
	s.Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","total_memory_mb":5000}`)
	i = r.calibrationInfoLocked(s)
	if len(i.skip) != 0 || !slices.Contains(i.needing, "fresh") {
		t.Fatalf("%+v", i)
	}
}
func TestCalibrationSchedulingClaimsBeforeReplyAndRejectsLateIdleStatus(t *testing.T) {
	t.Setenv("LOGOS_CALIB_ENABLED", "true")
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	send := func(v any) {
		t.Helper()
		if e := wsjson.Write(ctx, peer, v); e != nil {
			t.Fatal(e)
		}
	}
	send(map[string]any{"type": "hello", "configured_models": []string{"missing"}, "actions": []string{"start_calibration_session", "stop_calibration_session", "get_calibration_status"}})
	status := map[string]any{"type": "status", "runtime": coldFixture(), "calibrating": false}
	send(status)
	for ctx.Err() == nil {
		r.mu.Lock()
		s := r.sessions[7]
		ready := s != nil && s.HasStatus && s.actions["get_calibration_status"]
		r.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	tick := func(in bool) <-chan bool {
		done := make(chan bool, 1)
		go func() {
			wait, e := r.CalibrationTick(ctx, in, 1)
			if e != nil {
				t.Error(e)
			}
			done <- wait
		}()
		return done
	}
	done := tick(true)
	var command struct {
		Action string
		ID     string `json:"cmd_id"`
		Params map[string]any
	}
	if e := wsjson.Read(ctx, peer, &command); e != nil || command.Action != "start_calibration_session" {
		t.Fatal(command, e)
	}
	if _, ok := command.Params["models"]; ok {
		t.Fatal("automatic session unexpectedly selected one model")
	}
	send(status)
	send(map[string]any{"type": "command_result", "cmd_id": command.ID, "success": true, "result": map[string]any{"ok": true}})
	if !<-done || !slices.Equal(r.CalibratingProviders(), []int64{7}) {
		t.Fatal("a stale pre-start status released the maintenance slot")
	}
	if !<-tick(true) {
		t.Fatal("active calibration lost priority over nightly benchmarks")
	}
	done = tick(false)
	if e := wsjson.Read(ctx, peer, &command); e != nil || command.Action != "stop_calibration_session" {
		t.Fatal(command, e)
	}
	send(map[string]any{"type": "event", "event": map[string]any{"event": "calibration_session_cancelled"}})
	send(map[string]any{"type": "command_result", "cmd_id": command.ID, "success": true})
	if <-done || len(r.CalibratingProviders()) != 0 {
		t.Fatal("out-of-window calibration did not release its slot")
	}
}
