package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Midpoints (ms) of 24 intervals between the last unchanged and first
// changed worker revision on a single development GPU, relative to request
// processing start. Reuse the same draw on release as a sensitivity model.
func replayFeedback(index int) time.Duration {
	ms := [...]float64{
		8.6585, 5.8925, 5.8985, 6.315, 5.7175, 6.2625, 6.1855, 5.6585,
		6.3875, 7.106, 8.552, 5.673, 6.955, 8.9705, 9.937, 6.6925,
		10.1985, 5.698, 6.2705, 9.833, 6.5655, 6.213, 6.7585, 6.947,
	}
	// Mix the request index so regular bursts do not repeat the same bucket.
	i := (uint64(index+1) * 11400714819323198485 >> 32) % uint64(len(ms))
	return time.Duration(ms[i]*float64(time.Millisecond) + .5)
}

// Occupancy arrives independently of device and vLLM sampling. In particular
// a finished stream must not manufacture a fresh cache or engine reading.
func (n *replayNode) reportCounts() {
	counts := make(map[string]*int, len(n.lanes))
	for id, l := range n.lanes {
		l.advance()
		running, waiting := l.counts()
		total := running + waiting
		counts[id] = &total
	}
	if len(counts) == 0 {
		return
	}
	f := Frame{Type: "lane_counts", LaneCounts: counts}
	if err := n.updates.expand(&f); err != nil {
		n.t.Error(err)
		return
	}
	if err := n.r.receive(n.s, f); err != nil {
		n.t.Error(err)
	}
}

func (n *replayNode) periodicReport(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.mu.Lock()
			n.report()
			n.mu.Unlock()
		}
	}
}

func TestReplayFeedbackKeepsEngineSampleUntilNextProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewRegistry(time.Minute)
		s, err := r.attach(ctx, nil, Admission{Provider: 1})
		if err != nil {
			t.Fatal(err)
		}
		p := &replayProfile{TP: 1, Loaded: 512, KV: 2048, Context: 1024, Prefill: 20, Decode: [4]float64{1, 1, 1, 1}}
		n := replayNode{t: t, r: r, s: s, feedback: true, gpus: 1, gpuMemory: replayGPU, profiles: map[string]*replayProfile{"m": p}, lanes: map[string]*replayLane{}}
		n.install("a", replayPlacement{"m", "0", true})
		n.report()
		go n.periodicReport(ctx)
		start := time.Now()
		req := &replayRequest{Index: 1}
		job := &replayJob{prompt: 10, output: 17, done: make(chan struct{})}
		n.mu.Lock()
		n.lanes["a"].add(job)
		n.changed(req)
		n.mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		r.mu.Lock()
		countOnly := len(s.warm.lanes) == 1 && s.warm.lanes[0].running == 1 && s.warm.lanes[0].engineRunning == 0 && engineTime(s, time.Now()).Equal(start)
		r.mu.Unlock()
		if !countOnly {
			t.Fatal("count update replaced the engine sample")
		}
		time.Sleep(14 * time.Second)
		synctest.Wait()
		r.mu.Lock()
		sampled := s.warm.lanes[0].engineRunning == 1 && engineTime(s, time.Now()).Equal(time.Now())
		r.mu.Unlock()
		if !sampled {
			t.Fatal("missing periodic engine reading")
		}
		// The stream ends between probes. Its release updates occupancy
		// immediately, but the last measured decode still protects the lane.
		<-job.done
		n.mu.Lock()
		n.changed(req)
		n.mu.Unlock()
		time.Sleep(time.Second)
		synctest.Wait()
		r.mu.Lock()
		row := s.residency.rows[0]
		held := string(row.Active) == "0" && busyLane(s, row) && s.warm.lanes[0].running == 1
		r.mu.Unlock()
		if !held {
			t.Fatal("release lost the count or discarded the last measured decode")
		}
		time.Sleep(time.Until(start.Add(30 * time.Second)))
		synctest.Wait()
		r.mu.Lock()
		defer r.mu.Unlock()
		if busyLane(s, s.residency.rows[0]) || s.warm.lanes[0].running != 0 || !engineTime(s, time.Now()).Equal(time.Now()) {
			t.Fatal("fresh idle probe did not release the lane")
		}
	})
}

func TestReplayServiceDependsOnActivityAtAdmission(t *testing.T) {
	now := time.Now()
	for i, starts := range [][]int{{}, {-1}, {-1, -1}, {-1, 1}} {
		e := replayEngine{profile: &replayProfile{}, last: now}
		for _, offset := range starts {
			e.active = append(e.active, &replayJob{first: now.Add(time.Duration(offset) * time.Second)})
		}
		req := replayRequest{Potential: []float64{.1, .2, .3, .4}}
		got := e.initialPrefill(&replayJob{request: &req})
		if got.Sub(now) != time.Duration(i+1)*100*time.Millisecond || req.Group != i || req.ServiceActual != req.Potential[i] {
			t.Fatalf("incorrect service case %d", i)
		}
	}
}
