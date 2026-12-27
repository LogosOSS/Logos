package worker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestQueuedWarmBookingsHonorPriorityRoleFIFOAndProviderScope(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx := t.Context()
	lanes := map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"serve","model":"m","runtime_state":"loaded"}]`)}
	for _, id := range []int64{1, 2} {
		s := &session{Snapshot: Snapshot{Provider: id, Heartbeat: time.Now(), HasStatus: true}}
		s.warm.observe(lanes)
		r.sessions[id] = s
	}
	queue := func(id int64, priority, role int, ctx context.Context) *warmWaiter {
		w := &warmWaiter{ctx: ctx, providers: []int64{id}, priority: QueuePriority{Value: priority, Role: role}}
		r.enqueueWarm("m", w)
		return w
	}
	low := queue(1, 1, 2, ctx)
	first := queue(1, 7, 1, ctx)
	second := queue(1, 7, 1, ctx)
	app := queue(1, 7, 2, ctx)
	high := queue(1, 10, 0, ctx)
	other := queue(2, 1, 0, ctx)
	abandoned, stop := context.WithCancel(ctx)
	cancelled := queue(1, 10, 2, abandoned)
	stop()
	r.dispatchWarm("m")
	if high.lease == nil || other.lease == nil || cancelled.lease != nil {
		t.Fatal("priority, affinity or cancellation lost")
	}
	for i, w := range []*warmWaiter{high, app, first, second, low} {
		if w.lease == nil {
			t.Fatalf("incorrect queue order at index %d", i)
		}
		w.lease.Release()
		r.dispatchWarm("m")
	}
	other.lease.Release()
	if len(r.warmQueue) != 0 {
		t.Fatal("empty model queue retained")
	}
}
