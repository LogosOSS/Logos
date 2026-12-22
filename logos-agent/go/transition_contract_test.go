package main

import (
	"slices"
	"testing"
)

func TestSessionLifecycleTransitions(t *testing.T) {
	for _, path := range [][]string{
		{"queued", "starting", "running", "succeeded"},
		{"running", "paused", "running", "finalizing", "succeeded"},
		{"finalizing", "failed"},
	} {
		for i, next := range path[1:] {
			if !slices.Contains(transitions[path[i]], next) {
				t.Errorf("missing transition %s to %s", path[i], next)
			}
		}
	}
	for _, status := range []string{"queued", "starting", "running", "paused", "finalizing"} {
		if !slices.Contains(transitions[status], "cancelled") {
			t.Errorf("cannot cancel %s", status)
		}
	}
	for _, status := range []string{"succeeded", "failed", "cancelled"} {
		if targets, ok := transitions[status]; !ok || len(targets) != 0 {
			t.Errorf("%s must be terminal: %v", status, targets)
		}
	}
	for _, pair := range [][2]string{{"queued", "running"}, {"paused", "starting"}, {"finalizing", "running"}, {"finalizing", "paused"}} {
		if slices.Contains(transitions[pair[0]], pair[1]) {
			t.Errorf("unexpected transition %s to %s", pair[0], pair[1])
		}
	}
}
