package worker

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDefaultResidencyUsesDemandAndETTFT(t *testing.T) {
	for _, key := range []string{"LOGOS_RESIDENCY_POLICY", "LOGOS_SCHEDULER_ETTFT_ENABLED"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRegistry(time.Minute)
	if simple, ettft := r.AutomaticRouting(); r.planner.mode != "demand" || simple || !ettft {
		t.Fatalf("default policy %q with flags %v, %v", r.planner.mode, simple, ettft)
	}
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "false")
	r = NewRegistry(time.Minute)
	if simple, ettft := r.AutomaticRouting(); r.planner.mode != "demand" || simple || ettft {
		t.Fatalf("disabled ETTFT changed policy or remained active: %q, %v, %v", r.planner.mode, simple, ettft)
	}
}

func TestResidencyPolicySnapshot(t *testing.T) {
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	var messages bytes.Buffer
	prior := log.Writer()
	log.SetOutput(&messages)
	defer log.SetOutput(prior)
	for _, tc := range []struct{ input, want string }{
		{"", "demand"}, {"  ", "demand"}, {"invalid", "demand"}, {"simple", "simple"}, {" SIMPLE ", "simple"},
		{"demand", "demand"}, {" DEMAND ", "demand"}, {"lru", "lru"}, {" LRU ", "lru"},
	} {
		messages.Reset()
		t.Setenv("LOGOS_RESIDENCY_POLICY", tc.input)
		r := NewRegistry(time.Minute)
		t.Setenv("LOGOS_RESIDENCY_POLICY", "different")
		simple, corrected := r.AutomaticRouting()
		if r.planner.mode != tc.want || simple != (tc.want == "simple") || corrected == simple {
			t.Fatalf("startup policy %q became %q with flags %v, %v", tc.input, r.planner.mode, simple, corrected)
		}
		if warned := strings.Contains(messages.String(), "falling back to 'demand'"); warned != (tc.input == "invalid") {
			t.Fatalf("unexpected startup log for %q: %s", tc.input, messages.String())
		}
	}
	if simple, corrected := new(Registry).AutomaticRouting(); !simple || corrected {
		t.Fatal("a zero-value registry must keep routing without a planner")
	}
}

func TestReplicationFlagTrimsWhitespace(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", true}, {"true", true}, {" 0 ", false}, {"\tNo", false}, {" FALSE ", false},
	} {
		t.Setenv("LOGOS_REPLICATE_ON_FREE_VRAM", tc.raw)
		if got := newResidencyPolicy().replicate; got != tc.want {
			t.Errorf("replication setting %q: got %t, want %t", tc.raw, got, tc.want)
		}
	}
}
