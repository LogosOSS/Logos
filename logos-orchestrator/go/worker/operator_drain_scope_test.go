package worker

import (
	"testing"
	"testing/synctest"
	"time"
)

// A manual drain takes one lane out of rotation. Its model may still have
// a busy replica with an idle GPU available on another worker.
func TestManualDrainPreservesOtherWorkerReplicaPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newDrainProbe(t)
		p.r.planner.mode = "simple"
		p.r.planner.replicate = true
		f := simpleFixture()
		_, peer, _ := simpleRegistry(t, f)
		peer.Provider = 8
		p.r.sessions[8] = peer
		p.s.writing <- struct{}{}
		p.start()
		observe := func() replicaOption {
			p.r.mu.Lock()
			defer p.r.mu.Unlock()
			now := time.Now()
			simpleReport(t, peer, f, now)
			return p.r.chooseSimpleReplica(now)
		}
		if observe().plan != nil {
			t.Error("counted an incomplete interval")
		}
		time.Sleep(8 * time.Second)
		choice := observe()
		if choice.target != peer || choice.plan == nil || choice.plan.model != "resident" || choice.plan.action != "add_lane" || choice.plan.params["gpu_devices"] != "1" {
			t.Errorf("lost the independent replica on the other worker: %+v", choice.plan)
		}
		p.ack(p.releaseDrainWriter())
		p.lane()["sleep_state"] = "sleeping"
		p.report()
		p.check(200, "slept", "")
	})
}

func (p *drainProbe) releaseDrainWriter() operatorCommand {
	p.t.Helper()
	<-p.s.writing
	return p.command("sleep_lane")
}

// Before the first idle snapshot the operator targets the lane ID. A
// queued command still targets this ID even if the worker reuses it.
func TestBenchmarkWaitTracksManualDrainModel(t *testing.T) {
	for _, tc := range []struct {
		name, model                string
		beforeIdle, missing, waits bool
	}{
		{"before idle original", "resident", true, false, false},
		{"before idle replacement", "replacement", true, false, true},
		{"after idle original", "resident", false, false, true},
		{"after idle replacement", "replacement", false, false, true},
		{"absent original", "resident", false, true, true},
		{"absent unrelated", "other", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newDrainProbe(t)
				p.s.writing <- struct{}{}
				if tc.beforeIdle {
					p.lane()["active_requests"] = 1
				}
				p.start()
				if (len(p.s.pending) == 0) != tc.beforeIdle {
					t.Error("unexpected initial drain phase")
				}
				saved := p.data["lanes"]
				if tc.missing {
					p.data["lanes"] = []any{}
				} else {
					p.lane()["active_requests"] = 0
					p.lane()["model"] = "replacement"
				}
				p.report()
				synctest.Wait()
				if !p.blocked() || len(p.s.pending) != 1 {
					t.Fatal("command did not reach the writer")
				}
				hold, err := p.r.ReserveBenchmark(7, p.s.ID, tc.model, -7, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer hold.Release()
				done := make(chan error, 1)
				go func() { done <- hold.WaitDrained(p.ctx) }()
				synctest.Wait()
				if (len(done) == 0) != tc.waits {
					t.Errorf("wrong benchmark state, expected to wait: %v", tc.waits)
				}
				if tc.missing {
					p.data["lanes"] = saved
					p.report()
				}
				p.ack(p.releaseDrainWriter())
				p.lane()["sleep_state"] = "sleeping"
				p.report()
				p.check(200, "slept", "")
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
