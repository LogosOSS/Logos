package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestWarmLaneAdmissionUsesLifecycleState(t *testing.T) {
	for _, ttl := range []string{"0", "1"} {
		t.Run("ttl="+ttl, func(t *testing.T) {
			t.Setenv("LOGOS_LANE_STATUS_TTL_S", ttl)
			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					probes.Add(1)
					_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
				case "/is_sleeping":
					_, _ = w.Write([]byte(`{"is_sleeping":false}`))
				case "/metrics":
				default:
					t.Errorf("unexpected probe %s", r.URL.Path)
				}
			}))
			defer server.Close()
			e := newLaneEngine(settings.Defaults())
			l := &managedLane{config: lane.Config{Model: "m"}, state: "loaded", port: server.Listener.Addr().(*net.TCPAddr).Port, process: &exec.Cmd{Process: &os.Process{Pid: 2147483640}}}
			l.config.Engine.Sleep = true
			e.lanes["m"] = l
			e.order = []string{"m"}
			ctx := t.Context()
			e.refreshLanes(ctx)
			if probes.Load() != 1 || len(l.observation.models) != 1 {
				t.Fatal("initial observation missing")
			}
			for _, age := range []time.Duration{0, time.Hour} {
				l.observation.at = time.Now().Add(-age)
				for range 2 {
					active, err := e.Acquire(ctx, "m")
					if err != nil {
						t.Fatal(err)
					}
					active.release()
				}
				if probes.Load() != 1 || l.active != 0 {
					t.Fatal("admission unexpectedly probed or leaked a reservation")
				}
			}
			e.refreshLanes(ctx)
			if probes.Load() != 2 {
				t.Fatal("expired telemetry was reused")
			}
			reject := func(reason string) {
				t.Helper()
				if _, err := e.Acquire(ctx, "m"); err == nil || l.active != 0 {
					t.Fatal("stale telemetry permitted routing after " + reason)
				}
			}
			l.sleeping = "sleeping"
			reject("sleep")
			l.sleeping = "awake"
			l.transition = "stopping"
			reject("shutdown")
			l.transition = ""
			code := 1
			l.exitCode = &code
			reject("exit")
			e.refreshLanes(ctx)
			if probes.Load() != 2 {
				t.Fatal("exited process probed again")
			}
		})
	}
}
