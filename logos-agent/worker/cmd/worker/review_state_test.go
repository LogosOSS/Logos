package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReviewDeliveryCheckpointsKeepEmptyLists(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state reviewState
	}{
		{"summary only", reviewState{Summary: true}},
		{"before thread resolution", reviewState{Replied: []int64{12}}},
		{"after resolution", reviewState{Replied: []int64{12}, Resolved: []string{"thread"}, Requested: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "review_reply_state.json")
			if err := tc.state.save(path); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var restored struct {
				Replied   []int64  `json:"replied"`
				Resolved  []string `json:"resolved_threads"`
				Summary   bool     `json:"summary_posted"`
				Requested bool     `json:"review_rerequested"`
			}
			if err := json.Unmarshal(data, &restored); err != nil {
				t.Fatal(err)
			}
			if restored.Replied == nil || restored.Resolved == nil ||
				!slices.Equal(restored.Replied, tc.state.Replied) || !slices.Equal(restored.Resolved, tc.state.Resolved) ||
				restored.Summary != tc.state.Summary || restored.Requested != tc.state.Requested {
				t.Fatalf("invalid review delivery checkpoint: %s", data)
			}
		})
	}
}
