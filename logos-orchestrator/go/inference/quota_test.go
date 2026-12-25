package inference

import (
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/identity"
)

func TestLongInferenceChargesTokensAfterIdleWindowSweep(t *testing.T) {
	var q localQuota
	rpm, tpm := int64(1), int64(100)
	caller := limitsFor(identity.Caller{ID: 1, LocalRPM: &rpm, LocalTPM: &tpm})
	start := time.Unix(1000, 0)
	if ok, reason := q.admit(caller, start); !ok {
		t.Fatal(reason)
	}

	// Another caller triggers a sweep while the first stream is still running.
	end := start.Add(6 * time.Minute)
	other := limitsFor(identity.Caller{ID: 2, LocalRPM: &rpm})
	if ok, reason := q.admit(other, end); !ok {
		t.Fatal(reason)
	}
	if q.windows[caller.id] != nil {
		t.Fatal("inactive request window was not reclaimed")
	}
	q.record(caller, tpm, end)
	if ok, reason := q.admit(caller, end.Add(time.Second)); ok || !strings.Contains(reason, "TPM") {
		t.Fatalf("completed stream must fill the token window: admitted=%t, reason=%q", ok, reason)
	}
	if ok, reason := q.admit(caller, end.Add(time.Minute+time.Nanosecond)); !ok {
		t.Fatalf("TPM rejection consumed an RPM slot: %s", reason)
	}
}

func TestTokenAccountingRequiresATokenLimit(t *testing.T) {
	var q localQuota
	rpm := int64(4)
	now := time.Unix(1000, 0)
	for _, caller := range []identity.Caller{{ID: 1}, {ID: 2, LocalRPM: &rpm}} {
		limits := limitsFor(caller)
		if ok, reason := q.admit(limits, now); !ok {
			t.Fatal(reason)
		}
		q.record(limits, 10, now)
	}
	if len(q.windows) != 1 || q.windows[2] == nil || len(q.windows[2].tokens) != 0 {
		t.Fatal("only the RPM window should be retained")
	}
}
