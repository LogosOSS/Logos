package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Each inspection returns the next health sample. Repeat the final sample
// until the stability window or the startup timeout is reached.
func TestWorkerVerificationTimeline(t *testing.T) {
	for _, tc := range []struct {
		name, states, reason string
		elapsed              time.Duration
	}{
		{"healthy", "healthy", "", 10 * time.Second},
		{"no probe", "none", "", 10 * time.Second},
		{"interrupted window", "healthy starting healthy", "", 20 * time.Second},
		{"ready at deadline", "starting starting starting starting starting starting healthy", "", 40 * time.Second},
		{"never ready", "starting", "not healthy after 30 s", 30 * time.Second},
		{"failed probe", "unhealthy", "unhealthy", 0},
		{"exit", "exited", "exited with code 1", 0},
		{"restarted", "restarted", "restarted 2 time(s)", 0},
		{"missing", "missing", "does not exist", 0},
		{"different image", "other", "unexpected image", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fakeDocker(t, `
set -- $SAMPLES
n=$(wc -l < "$TRACE")
while [ "$#" -gt 1 ] && [ "$n" -gt 1 ]; do shift; n=$((n-1)); done
SAMPLE=$1
image=expected; status=running; restarts=0; code=0; running=true
case "$SAMPLE" in
 missing) echo 'No such container' >&2; exit 1 ;;
 exited) status=exited; running=false; code=1 ;;
 restarted) restarts=2; SAMPLE=healthy ;;
 other) image=other ;;
 none) SAMPLE= ;;
esac
printf '[{"Image":"%s","RestartCount":%s,"State":{"Status":"%s","Running":%s,"ExitCode":%s,"Health":{"Status":"%s"}}}]' "$image" "$restarts" "$status" "$running" "$code" "$SAMPLE"
`)
				t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", "10")
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "5")
				t.Setenv("SAMPLES", tc.states)
				start := time.Now()
				err := verifyContainer(t.Context(), configuredEngine(false), "expected", 30*time.Second)
				if (err == nil) != (tc.reason == "") || !strings.Contains(fmt.Sprint(err), tc.reason) || time.Since(start) != tc.elapsed {
					t.Fatalf("after %v got %v, want %q after %v", time.Since(start), err, tc.reason, tc.elapsed)
				}
			})
		})
	}
}

func TestStoppedVerificationDoesNotInspectOrReportAnOutage(t *testing.T) {
	root := fakeDocker(t, "exit 1")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := verifyContainer(ctx, configuredEngine(false), "expected", time.Minute)
	if !errors.Is(err, context.Canceled) || observationFailed(err) {
		t.Fatalf("expected cancellation, got %T %v", err, err)
	}
	if _, err := os.Stat(filepath.Join(root, "trace")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected inspection", err)
	}
}

func TestVerificationKeepsInspectionFailuresSeparate(t *testing.T) {
	fakeDocker(t, "echo 'daemon unavailable' >&2; exit 1")
	err := verifyContainer(t.Context(), configuredEngine(false), "expected", time.Minute)
	if !observationFailed(err) || !strings.Contains(err.Error(), "daemon unavailable") {
		t.Fatal("expected a transient Docker failure", err)
	}
}
