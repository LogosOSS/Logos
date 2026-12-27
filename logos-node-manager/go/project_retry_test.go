package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestAgentStartStopsRetryingAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := fakeDocker(t, "echo 'service starting' >&2; exit 1")
		t.Setenv("NODE_MANAGER_KIND", "agent_worker")
		t.Setenv("NODE_MANAGER_SWAP_TIMEOUT_S", "10")
		t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
		dir := filepath.Join(stateDirectory(), "deployments")
		c := change{dir, newRecord(dir, "retry", "release", "test")}
		c.Record["phase"] = "swapping"
		e := configuredEngine(false)
		start := time.Now()
		if err := e.deployPhase(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		trace, err := os.ReadFile(filepath.Join(root, "trace"))
		if err != nil {
			t.Fatal(err)
		}
		if attempts := strings.Count(string(trace), " up "); attempts != 3 || time.Since(start) != 10*time.Second {
			t.Errorf("got %d attempts in %v, want attempts at 0, 5 and 10 seconds", attempts, time.Since(start))
		}
		r, err := loadRecord(dir, "retry")
		if err != nil || r["outcome"] != "failed" || r["failure"] != "swap_failed" {
			t.Fatal("unexpected swap outcome", r, err)
		}
		retries := 0
		for _, event := range snapshot(r)["events"].([]map[string]string) {
			if event["phase"] == "swapping" && strings.Contains(event["note"], "retrying docker compose up") {
				retries++
			}
		}
		if retries != 1 {
			t.Errorf("got %d retry notices for the same failure, want one", retries)
		}
	})
}
