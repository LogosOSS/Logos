package main

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func observedTestLane() (*laneEngine, *managedLane) {
	e := newLaneEngine(settings.Defaults())
	e.hostMemory = testHostMemory
	l := &managedLane{config: lane.Config{Model: "m"}, process: &exec.Cmd{Process: &os.Process{Pid: 2147483640}}, state: "loaded", sleeping: "awake"}
	l.config.Engine.Sleep = true
	e.lanes["m"] = l
	e.order = []string{"m"}
	return e, l
}

func TestExitedLaneDoesNotAdvertiseLastLiveSample(t *testing.T) {
	e, l := observedTestLane()
	l.observation = laneObservation{
		at: time.Now(), models: []map[string]any{{"name": "m"}},
		metrics: map[string]any{"requests_running": 4},
		usage:   device.ProcessUsage{VRAM: map[string]float64{"gpu": 8192}, Host: 2048, Source: "pss"},
	}
	live := e.laneStatusLocked(l)
	if live["runtime_state"] != "loaded" || live["effective_vram_mb"] != 8192.0 {
		t.Fatal(live)
	}
	for _, tc := range []struct {
		code                    int
		state, transition, want string
	}{
		{0, "loaded", "stopping", "stopped"},
		{1, "error", "", "error"},
	} {
		l.exitCode, l.state, l.transition = &tc.code, tc.state, tc.transition
		st := e.laneStatusLocked(l)
		if st["runtime_state"] != tc.want || st["sleep_state"] != "unknown" {
			t.Errorf("exit %d reports state=%v sleep=%v", tc.code, st["runtime_state"], st["sleep_state"])
		}
		if len(st["loaded_models"].([]map[string]any)) != 0 || st["backend_metrics"].(map[string]any)["requests_running"] != nil {
			t.Errorf("exit %d reports stale model or request data: %v", tc.code, st)
		}
		if number(st["effective_vram_mb"]) != 0 || number(st["host_ram_mb"]) != 0 {
			t.Errorf("exit %d reports stale memory use: %v", tc.code, st)
		}
		if _, err := e.Acquire(t.Context(), "m"); err == nil || l.active != 0 {
			t.Fatal("exited lane accepted a request")
		}
	}
}

func TestOnlyCurrentSamplesUpdateLaneAndMemoryProfile(t *testing.T) {
	e, l := observedTestLane()
	observe := func(ep laneEndpoint, asleep bool, mb float64) {
		sample := laneObservation{at: time.Now(), models: []map[string]any{{"name": "m"}}, usage: device.ProcessUsage{VRAM: map[string]float64{"gpu": mb}}}
		e.applyLaneObservation(ep, sample, nil, &asleep)
	}
	awake := e.endpoints()[0]
	l.transition = "falling_asleep"
	observe(awake, true, 512)
	if !l.observation.at.IsZero() {
		t.Error("accepted a sample during a sleep transition")
	}
	l.transition = ""
	l.sleepGeneration++
	l.sleeping = "sleeping"
	observe(awake, false, 8192)
	if l.sleeping != "sleeping" || !l.observation.at.IsZero() || e.profiles["m"]["sleeping_residual_mb"] != nil {
		t.Errorf("pre-sleep sample charged as residual: %v", e.profiles["m"])
	}
	asleep := e.endpoints()[0]
	observe(asleep, true, 512)
	if e.profiles["m"]["sleeping_residual_mb"] != 512.0 {
		t.Errorf("current sample missing: %v", e.profiles["m"])
	}
	l.sleepGeneration++
	l.sleeping = "awake"
	observe(asleep, true, 512)
	if l.sleeping != "awake" || e.profiles["m"]["loaded_vram_mb"] != nil {
		t.Errorf("pre-wake sample charged as loaded: %v", e.profiles["m"])
	}
	current := e.endpoints()[0]
	observe(current, false, 8192)
	if e.profiles["m"]["loaded_vram_mb"] != 8192.0 {
		t.Fatal(e.profiles["m"])
	}
	before := l.observation.at
	code := 1
	l.exitCode = &code
	l.state = "error"
	observe(current, true, 1)
	if l.sleeping != "awake" || l.observation.at != before {
		t.Error("late sample accepted after exit")
	}
	_, replacement := observedTestLane()
	replacement.sleeping = "sleeping"
	e.lanes["m"] = replacement
	l.exitCode = nil
	observe(current, false, 1)
	if replacement.sleeping != "sleeping" || !replacement.observation.at.IsZero() || l.observation.at != before {
		t.Error("late sample accepted after replacement")
	}
}
