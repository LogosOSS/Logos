package device

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestLiveHealthSharesAnOutstandingProbeAndSamplesAgain(t *testing.T) {
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	h := LiveHealth{probe: func(context.Context) map[string]any {
		n := calls.Add(1)
		if n == 1 {
			close(start)
			<-release
		}
		return map[string]any{"n": n}
	}}
	result := make(chan map[string]any)
	go func() { v, _ := h.Read(t.Context()); result <- v }()
	<-start
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := h.Read(canceled); err == nil {
		t.Fatal("canceled caller waited on the probe")
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	close(release)
	if (<-result)["n"] != int32(1) {
		t.Fatal("missing initial read")
	}
	v, _ := h.Read(t.Context())
	if v["n"] != int32(2) {
		t.Fatal("reused expired health", v)
	}
}

func TestStartedHealthProbeCanOverlapLaneMetrics(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	h := LiveHealth{probe: func(context.Context) map[string]any {
		close(started)
		<-release
		return map[string]any{"healthy": true}
	}}
	r := h.Start(t.Context())
	<-started
	if h.Start(t.Context()) != r {
		t.Fatal("overlapping RPCs did not share the driver probe")
	}
	close(release)
	status, err := r.Wait(t.Context())
	if err != nil || status["healthy"] != true {
		t.Fatal(status, err)
	}
}
