package worker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestWarmCapacityAndSessionReplacement(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 1, Heartbeat: time.Now(), HasStatus: true, Capabilities: []string{"m"}}}
	s.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"small","model":"m","runtime_state":"loaded","context_length":1024},{"lane_id":"large","model":"m","runtime_state":"running","context_length":8192}]`)})
	r.sessions[1] = s
	a, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 2048)
	if err != nil || a.Lane != "large" {
		t.Fatalf("fit %v %v", a, err)
	}
	short, done := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer done()
	if _, err := r.AcquireWarm(short, []int64{1}, "m", 2048); err == nil {
		t.Fatal("routed to shorter context while fitting lane occupied")
	}
	a.Release()
	a.Release()
	b, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 2048)
	if err != nil || b.Lane != "large" {
		t.Fatal(b, err)
	}
	replacement := &session{Snapshot: s.Snapshot}
	r.sessions[1] = replacement
	if _, err := b.Infer(t.Context(), map[string]any{}); err != ErrOffline {
		t.Fatal(err)
	}
	b.Release()
	if len(replacement.warm.active) != 0 || len(s.warm.active) != 0 {
		t.Fatal("reservation leaked across reconnect")
	}
}
func TestWarmAvoidsUnhealthyAndTransitioningLanes(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 1, Heartbeat: time.Now(), HasStatus: true}}
	r.sessions[1] = s
	for _, state := range []string{`{"node_health":{"healthy":false},"lanes":[{"lane_id":"a","model":"m","runtime_state":"loaded"}]}`, `{"lanes":[{"lane_id":"a","model":"m","runtime_state":"loaded","transition":"draining"}]}`, `{"lanes":[{"lane_id":"a","model":"m","runtime_state":"loaded","backend_metrics":{"queue_waiting":1}}]}`} {
		var runtime map[string]json.RawMessage
		_ = json.Unmarshal([]byte(state), &runtime)
		s.warm.observe(runtime)
		if got := r.acquireWarmLocked([]int64{1}, "m", 0, 0, nil); got != nil {
			t.Fatalf("booked unhealthy capacity for %s", state)
		}
	}
}
