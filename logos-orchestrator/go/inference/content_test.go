package inference

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"logos.local/orchestrator/identity"
)

func TestUsageAcrossChunkBoundaries(t *testing.T) {
	raw := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4,\"total_tokens\":13}}\n\ndata: [DONE]"
	tr := tracking{full: true}
	for i := 0; i < len(raw); i += 3 {
		if err := tr.feed([]byte(raw[i:min(len(raw), i+3)])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.end(); err != nil || tr.first == nil || tr.counts["total_tokens"] != 13 || tr.text.String() != "hello" {
		t.Fatalf("invalid result %v, %v", tr.counts, err)
	}
	early := tracking{}
	_ = early.feed([]byte("data: {\"choices\":[]}\n\n"))
	if early.end() == nil {
		t.Fatal("truncated stream settled as success")
	}
}
func TestLocalRateOverridesAndWindow(t *testing.T) {
	rpm, tpm := int64(100), int64(888)
	c := identity.Caller{ID: 5, LocalRPM: &rpm, LocalTPM: &tpm, Settings: json.RawMessage(`{"rpm_limit":50,"local_rpm_limit":2,"tpm_limit":12}`)}
	q := localQuota{}
	now := time.Now()
	if ok, _ := q.admit(c, now); !ok {
		t.Fatal("first admission rejected")
	}
	q.record(5, 12, now)
	if ok, reason := q.admit(c, now); ok || reason != "TPM limit reached (12/60s)" {
		t.Fatal(reason)
	}
	later := now.Add(time.Minute + time.Millisecond)
	for i := 0; i < 2; i++ {
		if ok, _ := q.admit(c, later); !ok {
			t.Fatal("RPM capacity lost")
		}
	}
	if ok, reason := q.admit(c, later); ok || reason != "RPM limit reached (2/60s)" {
		t.Fatal(reason)
	}
}
func TestGatewaySelectorAndLogOptOut(t *testing.T) {
	h := http.Header{"X-Logos-Gateway-Local-Deployment": {"42/~17,19"}}
	pin, bad := handoff(h)
	if bad != nil || pin.model != 42 || !pin.required[17] || pin.required[99] {
		t.Fatal(pin, bad)
	}
	for _, value := range []string{"17", "1/~-1", "1/2,3", "1/12345678901", "-1/2", "1/~2,"} {
		h.Set("X-Logos-Gateway-Local-Deployment", value)
		if _, bad = handoff(h); bad == nil {
			t.Fatal(value)
		}
	}
	h.Set("Logos-Logging", "unexpected")
	if logLevel(h, "FULL") != "BILLING" {
		t.Fatal("unknown consent opted into full logging")
	}
	raw := map[string]any{"messages": []any{map[string]any{"content": "abcd", "image_url": map[string]any{"url": "opaque"}}}, "max_tokens": json.Number("8")}
	if n := requestWindow(raw); n != 3010 {
		t.Fatal(n)
	}
}

func TestQueuePriorityPrecedence(t *testing.T) {
	p := policy{priority: 3}
	c := identity.Caller{Priority: 9, TeamPriority: 7, Kind: "application", Role: "logos_admin"}
	if q := p.queuePriority(c); q.Value != 9 || q.Role != 2 {
		t.Fatal(q)
	}
	c.Priority = 0
	c.Kind = "developer"
	if q := p.queuePriority(c); q.Value != 7 || q.Role != 1 {
		t.Fatal(q)
	}
	c.TeamPriority = 0
	c.Role = "app_developer"
	if q := p.queuePriority(c); q.Value != 3 || q.Role != 0 {
		t.Fatal(q)
	}
	if q := (policy{}).queuePriority(c); q.Value != 5 {
		t.Fatal(q)
	}
}

func TestClientDeadlineRejectsUnrepresentableValues(t *testing.T) {
	for _, v := range []any{nil, true, json.Number("0"), "-1", "inf", "nan", "1e60"} {
		if got := requestTimeout(v); got != 0 {
			t.Fatalf("%v = %v", v, got)
		}
	}
	if got := requestTimeout(json.Number("0.125")); got != 125*time.Millisecond {
		t.Fatal(got)
	}
}
