package worker

import (
	"testing"
	"testing/synctest"
)

// An unpinned benchmark waits on the model before selecting a lane.
// A command may have passed its last guard but still be waiting to write.
func TestBenchmarkWaitsForManualDrainBeforePinning(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		owner       int64
		waits       bool
	}{
		{"nightly", "resident", -7, true},
		{"manual", "resident", 7, true},
		{"unrelated", "other", -7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.s.writing <- struct{}{}
				p.start()
				if !p.blocked() || len(p.s.pending) != 1 {
					t.Fatal("command did not reach the writer")
				}
				hold, err := p.r.ReserveBenchmark(7, p.s.ID, tc.model, tc.owner, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer hold.Release()
				done := make(chan error, 1)
				go func() { done <- hold.WaitDrained(p.ctx) }()
				synctest.Wait()
				if (len(done) == 0) != tc.waits {
					t.Errorf("wrong reservation state before write, expected to wait: %v", tc.waits)
				}
				<-p.s.writing
				p.ack(p.command("sleep_lane"))
				synctest.Wait()
				if (len(done) == 0) != tc.waits {
					t.Errorf("wrong reservation state before status, expected to wait: %v", tc.waits)
				}
				p.lane()["sleep_state"] = "sleeping"
				p.report()
				p.check(200, "slept", "")
				synctest.Wait()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("completed drain still blocks benchmark")
				}
			})
		})
	}
}
