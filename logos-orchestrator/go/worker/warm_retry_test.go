package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestStreamRetryRechecksTheAuthorizedProvidersCurrentLane(t *testing.T) {
	r := NewRegistry(time.Minute)
	snapshot := func(id int64, rows string) *session {
		s := &session{Snapshot: Snapshot{Provider: id, Heartbeat: time.Now(), HasStatus: true, Capabilities: []string{"m"}}}
		s.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(rows)})
		return s
	}
	original := snapshot(1, `[{"lane_id":"before","model":"m","runtime_state":"loaded"}]`)
	alternate := snapshot(2, `[{"lane_id":"other","model":"m","runtime_state":"loaded"}]`)
	r.sessions[1], r.sessions[2] = original, alternate
	first, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 2048)
	if err != nil || first.Lane != "before" {
		t.Fatal(first, err)
	}
	first.Release()
	replacement := snapshot(1, `[{"lane_id":"before","model":"m","runtime_state":"loaded","transition":"draining"},{"lane_id":"after","model":"m","runtime_state":"loaded"}]`)
	r.sessions[1] = replacement
	next, err := first.Recheck(t.Context(), "m", 2048)
	if err != nil || next.Lane != "after" || next.Provider != 1 {
		t.Fatal(next, err)
	}
	next.Release()
	if len(original.warm.active) != 0 || len(replacement.warm.active) != 0 {
		t.Fatal("worker retained a finished reservation")
	}
	replacement.Capabilities = []string{"other"}
	if next, err := first.Recheck(t.Context(), "m", 2048); next != nil || !errors.Is(err, errNoRetryLane) {
		t.Fatal(next, err)
	}
	delete(r.sessions, 1)
	if next, err := first.Recheck(t.Context(), "m", 2048); next != nil || !errors.Is(err, errNoRetryLane) {
		t.Fatalf("retried outside the authorized provider: %v %v", next, err)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if _, err := first.Recheck(ctx, "m", 2048); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
