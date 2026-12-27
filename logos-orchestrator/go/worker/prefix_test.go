package worker

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPrefixHashesMatchWorkerRoutingReference(t *testing.T) {
	p := map[string]any{"system": strings.Repeat("Grüße&<>", 160), "messages": []any{map[string]any{"role": "user", "content": strings.Repeat("猫", 1200)}}}
	keys := prefixKeys(12, 1, p)
	expected := []string{"2c2aade2eef1f8ba0c13cc60e271f50f", "7cce490afe997a5c5cdc7e99ac181e31"}
	if len(keys) != len(expected) {
		t.Fatal(keys)
	}
	for i, k := range keys {
		if hex.EncodeToString(k.hash[:]) != expected[i] {
			t.Fatal(i, k)
		}
	}
	if len(prefixKeys(12, 1, map[string]any{"prompt": "tiny"})) != 0 || len(prefixKeys(12, 1, map[string]any{"prompt": strings.Repeat("🙂", 100000)})) != 32 {
		t.Fatal("wrong prefix bounds")
	}
	p["messages"] = append(p["messages"].([]any), map[string]any{"content": "another turn"})
	next := prefixKeys(12, 1, p)
	if next[0] != keys[0] || prefixKeys(99, 1, p)[0] == next[0] || prefixKeys(12, 2, p)[0] == next[0] {
		t.Fatal("stream or caller isolation")
	}
}
func TestPrefixRecencyAndExpiry(t *testing.T) {
	var c prefixCache
	now := time.Now()
	keys := prefixKeys(2, 1, map[string]any{"input": strings.Repeat("x", 2500)})
	c.record(keys, 2, now)
	c.record(keys[:1], 3, now)
	if c.lookup(keys, now) != 3 || c.lookup(keys[1:], now) != 2 || c.lookup(keys, now.Add(prefixTTL)) != 0 || len(c.entries) != 0 {
		t.Fatal("wrong match or expiry")
	}
	for i := range prefixCapacity + 4 {
		c.record([]prefixBlock{{model: int64(i)}}, 99, now)
	}
	if len(c.entries) != prefixCapacity || c.lookup([]prefixBlock{{model: 3}}, now) != 0 {
		t.Fatal("cache limit not enforced")
	}
}
func TestPrefixOnlyBreaksReadyPeerTies(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "simple")
	r := NewRegistry(time.Minute)
	now := time.Now()
	data := map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"ready","model":"m","runtime_state":"loaded"}]`)}
	for _, id := range []int64{1, 2} {
		s := &session{Snapshot: Snapshot{Provider: id, Heartbeat: now, HasStatus: true}}
		s.warm.observe(data)
		r.sessions[id] = s
	}
	payload := map[string]any{"prompt": strings.Repeat("cacheable ", 180)}
	ctx := r.WithPrefix(t.Context(), 42, 1, payload)
	r.prefix.record(prefixKeys(42, 1, payload), 2, now)
	ids := []int64{1, 2}
	first, err := r.AcquireWarm(ctx, ids, "m", 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Provider != 2 {
		t.Fatal("cached peer lost a fresh tie")
	}
	first.Release()
	// Both workers must have taken the same number of turns before the
	// next request can use the prefix to break a tie.
	other, err := r.AcquireWarm(t.Context(), ids, "m", 1)
	if err != nil || other.Provider == first.Provider {
		t.Fatalf("unbalanced worker turns: %v %v", other, err)
	}
	other.Release()
	repeat, err := r.AcquireWarm(ctx, ids, "m", 1)
	if err != nil || repeat.Provider != first.Provider {
		t.Fatalf("miss %v %v", repeat, err)
	}
	overflow, err := r.AcquireWarm(ctx, ids, "m", 1)
	if err != nil || overflow.Provider == repeat.Provider {
		t.Fatal("affinity skipped capacity gate")
	}
	repeat.Release()
	overflow.Release()
	t.Setenv("LOGOS_PREFIX_AFFINITY_ENABLED", "false")
	r = NewRegistry(time.Minute)
	if r.WithPrefix(t.Context(), 42, 1, payload).Value(prefixContextKey{}) != nil {
		t.Fatal("disabled")
	}
}

func TestPrefixProvidersSeparateModelsAndKeys(t *testing.T) {
	t.Setenv("LOGOS_PREFIX_AFFINITY_ENABLED", "true")
	r := NewRegistry(time.Minute)
	payload := map[string]any{"input": strings.Repeat("x", 2200)}
	now := time.Now()
	r.prefix.record(prefixKeys(7, 1, payload), 10, now)
	r.prefix.record(prefixKeys(7, 2, payload), 20, now)
	ids := []int64{1, 2, 3}
	if got := r.PrefixProviders(7, payload, ids); len(got) != 2 || got[1] != 10 || got[2] != 20 {
		t.Fatal(got)
	}
	for _, key := range []int{0, 8} {
		if len(r.PrefixProviders(key, payload, ids)) != 0 {
			t.Fatal("cross-key affinity")
		}
	}
}

func TestAutomaticReadinessReportsPeerWeight(t *testing.T) {
	r := peerFixture(t, "demand")
	for id, want := range map[int64]float64{1: 100, 2: 300} {
		state, ok := r.Estimate(id, "m", 0)
		if !ok || state.GPUWeight != want {
			t.Errorf("peer %d: %+v", id, state)
		}
	}
}
