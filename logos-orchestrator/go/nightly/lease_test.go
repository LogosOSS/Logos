package nightly

import (
	"errors"
	"testing"
	"time"

	"logos.local/orchestrator/worker"
)

func TestPreparationChecksLeasesBeforeTouchingWorker(t *testing.T) {
	a := API{Registry: worker.NewRegistry(time.Hour)}
	x := execution{api: &a, pair: 39, target: target{Provider: 28, Name: "demo"}}
	_, _, _, err := x.prepare(t.Context())
	if !errors.Is(err, stopped("lease_lost")) || x.hold != nil || x.journal != nil || len(a.rotation.holds) != 0 {
		t.Fatalf("unleased preparation reached worker or hold: %v", err)
	}
}
