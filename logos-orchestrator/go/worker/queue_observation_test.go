package worker

import (
	"testing"
	"time"
)

func TestQueueObservationMatchesAdmissionBucketsAndWaitingModels(t *testing.T) {
	for level, want := range map[int]string{1: "low", 3: "normal", 5: "normal", 10: "high"} {
		if got := (QueuePriority{Value: level}).Label(); got != want {
			t.Errorf("level %d: %s", level, got)
		}
	}
	r := NewRegistry(time.Minute)
	for _, model := range []string{"a", "b", "a"} {
		r.enqueueWarm(model, &warmWaiter{ctx: t.Context()})
	}
	running := r.Track("running", 1, 2, 3, 5)
	running.Start(2)
	defer running.Finish()
	if total, model := r.QueueDepth("a"); total != 3 || model != 2 {
		t.Fatalf("queue depth %d for all, %d for model", total, model)
	}
}
