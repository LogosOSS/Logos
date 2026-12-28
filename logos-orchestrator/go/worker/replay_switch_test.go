package worker

import (
	"maps"
	"testing"
	"testing/synctest"
)

func TestReplaySwitchWithoutSleep(t *testing.T) {
	for _, policy := range []string{"demand", "simple"} {
		t.Run(policy, func(t *testing.T) {
			t.Setenv("LOGOS_RESIDENCY_POLICY", policy)
			t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
			t.Setenv("LOGOS_CAPACITY_CYCLE_S", "1")
			a := &replayProfile{TP: 1, Loaded: 9000, Budget: 1024, KV: 21, Context: 32, Prefill: 10, Decode: [4]float64{1, 1, 1, 1}, Cold: 6, Unload: 4}
			b := &replayProfile{TP: 1, Loaded: 8000, Budget: 1024, KV: 64, Context: 32, MaxSequences: 1, Prefill: 16, Decode: [4]float64{1, 1, 1, 1}, Cold: 11, Unload: 3}
			input := replayInput{
				Policy: policy, NoSleep: true, GPUs: 1, GPUMemory: 12124, Models: map[string]*replayProfile{"a": a, "b": b},
				Initial: [][]replayPlacement{{{"a", "0", true}, {"b", "0", false}}},
				Patterns: [][]replayRequest{{
					{Model: "a", Prompt: 10, Output: 10},
					{Model: "a", Prompt: 10, Output: 10, Arrival: .2},
					{Model: "b", Prompt: 8, Output: 2, Arrival: 1},
					{Model: "b", Prompt: 8, Output: 2, Arrival: 31},
					{Model: "a", Prompt: 10, Output: 2, Arrival: 76.25},
				}},
			}
			var actions map[string]int
			synctest.Test(t, func(t *testing.T) { actions = replayRun(t, &input) })
			if !maps.Equal(actions, map[string]int{"delete_lane": 2, "add_lane": 2}) {
				t.Fatalf("unexpected commands %v", actions)
			}
			jobs := input.Patterns[0]
			for i, job := range jobs {
				if !job.OK || job.First == nil {
					t.Fatalf("job %d did not finish", i)
				}
			}
			// Two prefixes of 11 tokens cannot coexist. The second stream
			// waits inside the engine before the planner can release the GPU.
			if jobs[0].Last != 10 || jobs[1].Queue != 0 || jobs[1].Arrival+jobs[1].Last != 20 {
				t.Fatalf("invalid KV or stream timing: %+v", jobs[:2])
			}
			// A scheduler tick may add up to one cycle. Both B requests share
			// one load and must wait for the full release and startup delay.
			load, next := jobs[2], jobs[3]
			ready := load.Arrival + load.Queue
			if ready < 20+a.Unload+b.Cold || ready > 21+a.Unload+b.Cold || *load.First != load.Queue+.5 {
				t.Fatalf("incorrect switch to b: %+v", load)
			}
			// This engine has space for both prefixes but only one sequence.
			if next.Arrival+next.Queue < ready || next.Arrival+*next.First != load.Arrival+load.Last+.5 {
				t.Fatalf("second stream bypassed the sequence limit: %+v", next)
			}
			back := jobs[4]
			if back.Queue < b.Unload+a.Cold || back.Queue > 1+b.Unload+a.Cold || *back.First != back.Queue+1 {
				t.Fatalf("incorrect switch back to a: %+v", back)
			}
		})
	}
}

func TestReplayWithoutSleepStartsWithNoStandby(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	p := &replayProfile{TP: 2, Loaded: 79000, Budget: 4096, KV: 100, Context: 100, Prefill: 10, Decode: [4]float64{1, 1, 1, 1}, Cold: 12, Unload: 3, Wake: 1}
	input := replayInput{
		Policy: "demand", NoSleep: true, Models: map[string]*replayProfile{"a": p},
		Initial:  [][]replayPlacement{{{"a", "0,1", false}}},
		Patterns: [][]replayRequest{{{Model: "a", Prompt: 10, Output: 2}}},
	}
	var actions map[string]int
	synctest.Test(t, func(t *testing.T) { actions = replayRun(t, &input) })
	job := input.Patterns[0][0]
	if !maps.Equal(actions, map[string]int{"add_lane": 1}) || !job.OK || job.Tier != "cold" || job.Queue != p.Cold || job.First == nil || *job.First != p.Cold+1 {
		t.Fatalf("expected full two-GPU load, got actions=%v job=%+v", actions, job)
	}
}
