package main

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentAdmissionWhileSleepProbeIsPending(t *testing.T) {
	for _, ttl := range []string{"0", "1"} {
		t.Run("ttl="+ttl, func(t *testing.T) {
			t.Setenv("LOGOS_LANE_STATUS_TTL_S", ttl)
			e, l := observedTestLane()
			l.observation.at = time.Now().Add(-time.Hour)
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var probes atomic.Int32
			mockLaneStatus(t, func(req *http.Request) (int, string, error) {
				probes.Add(1)
				switch req.URL.Path {
				case "/v1/models":
					return 200, `{"data":[{"id":"m"}]}`, nil
				case "/metrics":
					return 200, "", nil
				case "/is_sleeping":
					select {
					case <-entered:
						t.Error("another sleep probe while the first is pending")
					default:
						close(entered)
						<-resume
					}
					return 200, `{"is_sleeping":false}`, nil
				default:
					t.Errorf("unexpected probe %s", req.URL.Path)
					return 404, "", nil
				}
			})
			go func() { defer close(done); e.refreshLanes(t.Context()) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				close(resume)
				t.Fatal("lane probe did not start")
			}
			var clients sync.WaitGroup
			for range 8 {
				clients.Go(func() {
					admission, err := e.Acquire(t.Context(), "m")
					if err != nil {
						t.Error(err)
						return
					}
					admission.release()
				})
			}
			drained := make(chan struct{})
			go func() { clients.Wait(); close(drained) }()
			select {
			case <-drained:
			case <-time.After(2 * time.Second):
				t.Error("admission waited for background telemetry")
			}
			close(resume)
			<-done
			<-drained
			if probes.Load() != 3 || l.active != 0 {
				t.Errorf("probes=%d active=%d", probes.Load(), l.active)
			}
		})
	}
}
