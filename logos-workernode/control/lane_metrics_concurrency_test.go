package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"

	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestOverlappingLanesRefreshByLifecycleRevision(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var models, metrics atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			models.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
		case "/metrics":
			metrics.Add(1)
			entered <- struct{}{}
			<-release
		}
	}))
	defer server.Close()
	// The external engine PID is only used to read /proc memory statistics.
	e := newLaneEngine(settings.Defaults())
	l := &managedLane{config: lane.Config{Model: "m"}, state: "loaded", port: server.Listener.Addr().(*net.TCPAddr).Port, process: &exec.Cmd{Process: &os.Process{Pid: 2147483640}}}
	e.lanes["m"] = l
	e.order = []string{"m"}
	finished := make(chan struct{}, 2)
	go func() { e.refreshLanes(t.Context()); finished <- struct{}{} }()
	<-entered
	canceled, stop := context.WithCancel(t.Context())
	stop()
	e.refreshLanes(canceled)
	e.mu.Lock()
	e.changedLocked()
	e.mu.Unlock()
	go func() { e.refreshLanes(t.Context()); finished <- struct{}{} }()
	<-entered
	close(release)
	<-finished
	<-finished
	if models.Load() != 2 || metrics.Load() != 2 || len(l.observation.models) != 1 {
		t.Fatal(models.Load(), metrics.Load(), l.observation.models)
	}
}
