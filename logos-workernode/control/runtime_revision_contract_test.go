package main

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/worker/device"
)

func TestRuntimeRevisionPredatesOverlappingLaneReplacement(t *testing.T) {
	e, _ := observedTestLane()
	e.gpu = device.NewNvidiaAt("")
	e.health = e.gpu.LiveHealth()
	entered, finish := make(chan struct{}), make(chan struct{})
	var probes atomic.Int32
	mockLaneStatus(t, func(req *http.Request) (int, string, error) {
		switch req.URL.Path {
		case "/v1/models":
			if probes.Add(1) == 1 {
				close(entered)
				<-finish
			}
			return 200, `{"data":[{"id":"m"}]}`, nil
		case "/metrics":
			return 200, "", nil
		case "/is_sleeping":
			return 200, `{"is_sleeping":false}`, nil
		default:
			t.Errorf("unexpected probe %s", req.URL.Path)
			return 404, "", nil
		}
	})
	before, _, _, _ := e.BridgeStatus()
	done := make(chan struct{})
	var result map[string]any
	var err error
	go func() { defer close(done); result, err = e.Runtime(t.Context()) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(finish)
		t.Fatal("lane probe did not start")
	}
	_, replacement := observedTestLane()
	e.mu.Lock()
	e.lanes["m"] = replacement
	e.changedLocked()
	e.mu.Unlock()
	after, _, _, _ := e.BridgeStatus()
	close(finish)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if got := result["lifecycle_revision"]; got != before || before == after || !replacement.observation.at.IsZero() {
		t.Errorf("sample overlapping a replacement reported revision %v, want %d", got, before)
	}
	current, err := e.Runtime(t.Context())
	if err != nil || current["lifecycle_revision"] != after || len(replacement.observation.models) != 1 {
		t.Errorf("new sample did not cover revision %d: %v", after, err)
	}
}
