package inference

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/worker"
)

func TestUsageAcrossChunkBoundaries(t *testing.T) {
	raw := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4,\"total_tokens\":13}}\n\ndata: [DONE]"
	tr := tracking{full: true}
	for i := 0; i < len(raw); i += 3 {
		if err := tr.feed([]byte(raw[i:min(len(raw), i+3)])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.end(t.Context(), nil); err != nil || tr.first == nil || tr.counts["total_tokens"] != 13 || tr.text.String() != "hello" {
		t.Fatalf("invalid result %v, %v", tr.counts, err)
	}
	early := tracking{}
	_ = early.feed([]byte("data: {\"choices\":[]}\n\n"))
	if early.end(t.Context(), nil) == nil {
		t.Fatal("truncated stream settled as success")
	}
}

func TestLocalStreamReportsCachedPromptTokens(t *testing.T) {
	cloud := func(context.Context) ([]gatewayclient.ProviderHealth, error) { return nil, nil }
	api := API{Metrics: monitoring.NewMetrics("fixture", worker.NewRegistry(time.Minute), cloud)}
	api.Metrics.Begin()
	tr := tracking{path: "v1/chat/completions"}
	stream := `data: {"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":60}}}

data: [DONE]
`
	if err := tr.feed([]byte(stream)); err != nil {
		t.Fatal(err)
	}
	if err := tr.end(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	api.finishMetrics("sample", "node", "success", time.Second, tr.counts)
	mux := http.NewServeMux()
	api.Metrics.Routes(mux)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	for _, line := range []string{
		`logos_prompt_tokens_total{model="sample",provider="node"} 100`,
		`logos_generation_tokens_total{model="sample",provider="node"} 40`,
		`logos_cached_prompt_tokens_total{model="sample",provider="node"} 60`,
		`logos_request_context_tokens_sum{model="sample"} 140`,
	} {
		if !strings.Contains(w.Body.String(), line+"\n") {
			t.Errorf("missing metric %q, normalized usage %v", line, tr.counts)
		}
	}
}

func TestLocalRateOverridesAndWindow(t *testing.T) {
	rpm, tpm := int64(100), int64(888)
	c := limitsFor(identity.Caller{ID: 5, LocalRPM: &rpm, LocalTPM: &tpm, Settings: json.RawMessage(`{"rpm_limit":50,"local_rpm_limit":2,"tpm_limit":12}`)})
	q := localQuota{}
	now := time.Now()
	if ok, _ := q.admit(c, now); !ok {
		t.Fatal("first admission rejected")
	}
	q.record(c, 12, now)
	for _, elapsed := range []time.Duration{0, time.Minute} {
		if ok, reason := q.admit(c, now.Add(elapsed)); ok || reason != "TPM limit reached (12/60s)" {
			t.Fatalf("after %v: admitted=%t, reason=%q", elapsed, ok, reason)
		}
	}
	later := now.Add(time.Minute + time.Nanosecond)
	for i := 0; i < 2; i++ {
		if ok, _ := q.admit(c, later); !ok {
			t.Fatal("RPM capacity lost")
		}
	}
	if ok, reason := q.admit(c, later.Add(time.Minute)); ok || reason != "RPM limit reached (2/60s)" {
		t.Fatal(reason)
	}
	if ok, reason := q.admit(c, later.Add(time.Minute+time.Nanosecond)); !ok {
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
}

func TestRequestWindowUsesPromptEstimate(t *testing.T) {
	raw := map[string]any{"messages": []any{map[string]any{"content": "abcd", "image_url": map[string]any{"url": "opaque"}}}, "max_tokens": json.Number("8")}
	if n := requestWindow(raw, promptEstimate(raw)); n != 3010 {
		t.Fatal(n)
	}
	if n := requestWindow(raw, 0); n != 0 {
		t.Fatal(n)
	}
	if n := requestWindow(nil, 42); n != 23042 {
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

func TestClassifierPromptsFromChatAndResponses(t *testing.T) {
	for _, tc := range []struct{ body, user, system string }{
		{`{"messages":[{"role":"system","content":"first"},{"role":"developer","content":"current"},{"role":"user","content":"earlier"},{"role":"user","content":[{"type":"text","text":"one"},{"type":"image","url":"not text"},{"type":"input_text","text":"two"}]}]}`, "one two", "current"},
		{`{"input":"question","instructions":"guide"}`, "question", "guide"},
		{`{"input":[{"role":"user","content":"hello"}]}`, "hello", ""},
	} {
		var p map[string]any
		if err := json.Unmarshal([]byte(tc.body), &p); err != nil {
			t.Fatal(err)
		}
		if u, s := prompts(p); u != tc.user || s != tc.system {
			t.Fatalf("got %q / %q", u, s)
		}
	}
}

func TestEmptyToolDeltaDoesNotRecordFirstToken(t *testing.T) {
	var tr tracking
	for _, payload := range []string{`{"choices":[{"delta":{"tool_calls":null}}]}`, `{"choices":[{"delta":{"tool_calls":[]}}]}`} {
		if err := tr.event([]byte(payload)); err != nil || tr.first != nil {
			t.Fatalf("%s recorded first token: %v", payload, err)
		}
	}
	if err := tr.event([]byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup"}}]}}]}`)); err != nil || tr.first == nil {
		t.Fatalf("tool event missing: %v", err)
	}
}
func TestLargeRequestedWindowCannotWrap(t *testing.T) {
	n := requestWindow(map[string]any{"max_tokens": json.Number(strconv.Itoa(math.MaxInt))}, 2)
	if n != math.MaxInt {
		t.Fatal(n)
	}
}
func TestJobTargetRejectsNonStringModel(t *testing.T) {
	_, _, _, _, code, _ := (&API{}).JobTarget(httptest.NewRequest("POST", "/jobs/v1/completions", nil), identity.Caller{}, map[string]any{"model": true})
	if code != 400 {
		t.Fatal(code)
	}
}
func TestModelSelectionBalancesReadinessWithinPolicy(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	a := API{Workers: worker.NewRegistry(time.Minute)}
	all := []deployment{
		{model: 1, provider: 10, name: "first", kind: "logosnode", privacy: "LOCAL"},
		{model: 2, provider: 11, name: "second", kind: "cloud", privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER"},
		{model: 3, provider: 12, name: "denied", kind: "logosnode", privacy: "LOCAL"},
	}
	ranked := []classification.Candidate{{ModelID: 1, Weight: 8}, {ModelID: 2, Weight: 7.8}}
	for _, tc := range []struct {
		privacy string
		delay   float64
		online  bool
		want    int64
	}{
		{"CLOUD_NOT_IN_EU_BY_US_PROVIDER", 0, true, 1},
		{"CLOUD_NOT_IN_EU_BY_US_PROVIDER", 45, true, 2},
		{"LOCAL", 45, true, 1},
		{"LOCAL", 0, false, 0},
	} {
		got := a.bestReadyModel(all, ranked, policy{privacy: tc.privacy}, func(id int64, model string) (worker.Readiness, bool) {
			if id != 10 || model != "first" {
				t.Fatalf("unranked deployment considered: %d %s", id, model)
			}
			return worker.Readiness{Seconds: tc.delay}, tc.online
		})
		if got.model != tc.want {
			t.Errorf("%+v => %d", tc, got.model)
		}
	}
}

func TestSettlementWhenTheClientClosesAnEventStream(t *testing.T) {
	client, cancel := context.WithCancel(t.Context())
	cancel()
	const usage = "data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n"
	const done = "data: [DONE]\n\n"
	const messages = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	failed := tracking{path: "v1/responses", full: true}
	if err := failed.feed([]byte("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\"}}\n\n")); err != nil {
		t.Fatal(err)
	}
	if err := failed.end(client, context.Canceled); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("provider error followed by a client close: %v", err)
	}
	providerErr := errors.New("worker transport failed")
	for _, tc := range []struct {
		name, path, events   string
		ctx                  context.Context
		transferErr, wantErr error
	}{
		{"chat closed after done", "v1/chat/completions", usage + done, client, context.Canceled, nil},
		{"messages closed after stop", "v1/messages", messages, client, context.Canceled, nil},
		{"chat closed before done", "v1/chat/completions", usage, client, context.Canceled, context.Canceled},
		{"independent worker cancellation", "v1/chat/completions", usage + done, t.Context(), context.Canceled, context.Canceled},
		{"worker error", "v1/chat/completions", usage + done, client, providerErr, providerErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := tracking{path: tc.path, full: true}
			if err := tr.feed([]byte(tc.events)); err != nil {
				t.Fatal(err)
			}
			if err := tr.end(tc.ctx, tc.transferErr); !errors.Is(err, tc.wantErr) {
				t.Fatalf("stream completion: got %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && (tr.counts["prompt_tokens"] != 3 || tr.counts["completion_tokens"] != 2 || len(tr.response) == 0) {
				t.Fatalf("missing final response or provider counts: %+v", tr.observation)
			}
		})
	}
}

func TestAutomaticModelRoutingModes(t *testing.T) {
	local := deployment{model: 1, provider: 10, name: "preferred", kind: "logosnode", privacy: "LOCAL"}
	cloud := deployment{model: 2, provider: 11, name: "alternate", kind: "cloud", privacy: "CLOUD_IN_EU_BY_EU_PROVIDER"}
	p := policy{privacy: cloud.privacy}
	for _, tc := range []struct {
		mode, enabled, tier string
		weight              float64
		want                int64
	}{
		{"", "true", "cold", 8, 2},
		{"simple", "true", "cold", 8, 1},
		{"simple", "true", "cold", 7.8, 2},
		{"simple", "false", "warm", 7.8, 1},
		{"demand", "true", "cold", 8, 2},
		{"demand", "false", "cold", 8, 1},
		{"lru", "true", "cold", 8, 2},
		{"lru", "false", "cold", 8, 1},
	} {
		t.Setenv("LOGOS_RESIDENCY_POLICY", tc.mode)
		t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", tc.enabled)
		ranked := []classification.Candidate{{ModelID: 1, Weight: tc.weight}, {ModelID: 2, Weight: 7.8}}
		a := API{Workers: worker.NewRegistry(time.Minute)}
		got := a.bestReadyModel([]deployment{cloud, local}, ranked, p, func(int64, string) (worker.Readiness, bool) {
			return worker.Readiness{Seconds: 45, Tier: tc.tier}, true
		})
		if got.model != tc.want {
			t.Errorf("%+v selected model %d", tc, got.model)
		}
	}
}

func TestAutomaticSingleModelUsesTrueWait(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_SCHEDULER_ETTFT_ENABLED", "true")
	a := API{Workers: worker.NewRegistry(time.Minute)}
	all := []deployment{
		{model: 1, provider: 10, name: "model", kind: "logosnode", privacy: "LOCAL"},
		{model: 1, provider: 11, name: "model", kind: "logosnode", privacy: "LOCAL"},
	}
	ranked := []classification.Candidate{{ModelID: 1, Weight: 1}}
	got := a.bestReadyModel(all, ranked, policy{privacy: "LOCAL"}, func(id int64, _ string) (worker.Readiness, bool) {
		return worker.Readiness{Seconds: map[int64]float64{10: 600, 11: 61}[id]}, true
	})
	if got.provider != 11 {
		t.Fatalf("selected provider %d above the correction horizon", got.provider)
	}
}
