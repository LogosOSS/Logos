package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/worker/device"
)

type statusTransport func(*http.Request) (*http.Response, error)

func (transport statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func mockLaneStatus(t *testing.T, respond func(*http.Request) (int, string, error)) {
	t.Helper()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = statusTransport(func(req *http.Request) (*http.Response, error) {
		code, raw, err := respond(req)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(raw)), Header: make(http.Header)}, nil
	})
}

func TestStartupProbesCannotArmRecoveryBeforeReadiness(t *testing.T) {
	e, l := observedTestLane()
	l.state = "starting"
	starting := e.endpoints()[0]
	start := time.Now()
	sample := func(ep laneEndpoint, offset time.Duration) {
		e.applyLaneObservation(ep, laneObservation{
			at: start.Add(offset), usage: device.ProcessUsage{Host: 1024},
		}, context.DeadlineExceeded, nil)
	}
	for i := range 5 {
		sample(starting, time.Duration(i)*time.Minute)
	}
	if l.livenessFailures != 0 || !l.stuckSince.IsZero() {
		t.Fatalf("recovery armed during startup after %d failed probes", l.livenessFailures)
	}
	if l.observation.usage.Host != 1024 {
		t.Fatal("startup memory observations were lost")
	}
	l.state = "loaded"
	// A probe in flight during startup finishes after the first healthy response.
	sample(starting, 5*time.Minute)
	loaded := e.endpoints()[0]
	sample(loaded, 6*time.Minute)
	sample(loaded, 7*time.Minute)
	if l.livenessFailures != 2 || !l.stuckSince.IsZero() {
		t.Fatal("startup failures counted against the running process")
	}
	sample(loaded, 8*time.Minute)
	if !l.stuckSince.Equal(start.Add(8 * time.Minute)) {
		t.Fatal("three failures after readiness must still arm recovery")
	}
}

func TestSleepProbeKeepsAdmissionConsistentWithKnownState(t *testing.T) {
	for _, tc := range []struct {
		name, body, initial, want string
		code, failures            int
	}{
		{"number one", `{"is_sleeping":1}`, "awake", "sleeping", 200, 0},
		{"nonzero decimal", `{"is_sleeping":0.5}`, "awake", "sleeping", 200, 0},
		{"zero", `{"is_sleeping":0}`, "sleeping", "awake", 200, 0},
		{"boolean", `{"is_sleeping":false}`, "sleeping", "awake", 200, 0},
		{"wrong type", `{"is_sleeping":"false"}`, "sleeping", "sleeping", 200, 0},
		{"absent", `{}`, "sleeping", "sleeping", 200, 0},
		{"malformed", `{"is_sleeping":`, "sleeping", "sleeping", 200, 2},
		{"unsupported", `{}`, "sleeping", "sleeping", 404, 2},
		{"timeout", "", "sleeping", "sleeping", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, l := observedTestLane()
			l.sleeping, l.livenessFailures = tc.initial, 2
			mockLaneStatus(t, func(req *http.Request) (int, string, error) {
				switch req.URL.Path {
				case "/v1/models":
					return 200, `{"data":[{"id":"m"}]}`, nil
				case "/metrics":
					return 200, "", nil
				case "/is_sleeping":
					if tc.code == 0 {
						return 0, "", context.DeadlineExceeded
					}
					return tc.code, tc.body, nil
				default:
					t.Errorf("unexpected probe %s", req.URL.Path)
					return 404, "", nil
				}
			})
			e.refreshLanes(t.Context())
			if l.sleeping != tc.want || l.livenessFailures != tc.failures {
				t.Errorf("state=%s failures=%d, want %s and %d", l.sleeping, l.livenessFailures, tc.want, tc.failures)
			}
			active, err := e.Acquire(t.Context(), "m")
			if err == nil {
				active.release()
			}
			if (err == nil) != (tc.want == "awake") {
				t.Errorf("admission after %s: %v", tc.name, err)
			}
		})
	}
}

func TestSleepWakeDoesNotRelabelPreviousTelemetry(t *testing.T) {
	for _, wake := range []bool{false, true} {
		target, state := "sleeping", "sleeping"
		if wake {
			target, state = "awake", "loaded"
		}
		t.Run(target, func(t *testing.T) {
			e, l := observedTestLane()
			e.gpu = device.NewNvidiaAt("")
			mockLaneStatus(t, func(req *http.Request) (int, string, error) {
				if req.Method != http.MethodPost || req.URL.Path != "/sleep" && req.URL.Path != "/wake_up" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
				}
				return 200, "{}", nil
			})
			l.observation = laneObservation{
				at: time.Now(), models: []map[string]any{{"name": "m"}},
				metrics: map[string]any{"requests_running": 4},
				usage:   device.ProcessUsage{VRAM: map[string]float64{"gpu": 8192}, Host: 2048, Source: "pss"},
			}
			if wake {
				l.sleeping = "sleeping"
				l.observation.models = nil
				l.observation.usage.VRAM["gpu"] = 512
			}
			l.stuckSince = time.Now().Add(-time.Hour)
			previous := e.endpoints()[0]
			stale := l.observation
			status, err := e.sleepWake(t.Context(), "m", wake, map[string]any{"mode": "force"})
			if err != nil {
				t.Fatal(err)
			}
			// A probe that started under the previous state finishes late.
			if !l.stuckSince.IsZero() {
				t.Error("a completed transition retained the previous stall deadline")
			}
			stale.at = time.Now()
			e.applyLaneObservation(previous, stale, nil, &wake)
			for _, snapshot := range []map[string]any{status, e.laneStatusLocked(l)} {
				if snapshot["runtime_state"] != state || snapshot["sleep_state"] != target {
					t.Errorf("state=%v sleep=%v", snapshot["runtime_state"], snapshot["sleep_state"])
				}
				if number(snapshot["effective_vram_mb"]) != 0 || number(snapshot["host_ram_mb"]) != 0 ||
					len(snapshot["loaded_models"].([]map[string]any)) != 0 || snapshot["backend_metrics"].(map[string]any)["requests_running"] != nil {
					t.Errorf("old sample in %s response: VRAM=%v RAM=%v", target, snapshot["effective_vram_mb"], snapshot["host_ram_mb"])
				}
			}
		})
	}
}

func TestOverlappingStatusRefreshRejectsOldSleepState(t *testing.T) {
	e, l := observedTestLane()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	mockLaneStatus(t, func(req *http.Request) (int, string, error) {
		switch req.URL.Path {
		case "/v1/models":
			return 200, `{"data":[{"id":"m"}]}`, nil
		case "/metrics":
			return 200, "", nil
		case "/is_sleeping":
			if calls.Add(1) == 1 {
				close(entered)
				<-release
				return 200, `{"is_sleeping":false}`, nil
			}
			return 200, `{"is_sleeping":true}`, nil
		default:
			t.Errorf("unexpected probe %s", req.URL.Path)
			return 404, "", nil
		}
	})
	go func() { defer close(done); e.refreshLanes(t.Context()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("lane probe did not start")
	}
	// A canceled waiter can leave without canceling the shared probe.
	canceled, stop := context.WithCancel(t.Context())
	stop()
	e.refreshLanes(canceled)
	e.mu.Lock()
	e.changedLocked()
	e.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	e.refreshLanes(ctx)
	close(release)
	<-done
	if ctx.Err() != nil || calls.Load() != 2 || l.sleeping != "sleeping" {
		t.Errorf("overlapping refreshes made %d probes and reported %q", calls.Load(), l.sleeping)
	}
}
