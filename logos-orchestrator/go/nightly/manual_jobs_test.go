package nightly

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func anyData(t *testing.T, raw string) data {
	t.Helper()
	var result data
	if e := decode([]byte(raw), &result); e != nil {
		t.Fatal(e)
	}
	return result
}

func TestManualRunSettingsBoundsAndConsistentBatch(t *testing.T) {
	p, e := parseRunRequest(anyData(t, `{"model_provider_id":12,"unused":9}`))
	if e != nil || p.Pair != 12 || p.Samples != 5 || p.Seed != 42 || p.Overrides == nil {
		t.Fatal(p, e)
	}
	for _, k := range []string{`"samples":101`, `"max_output_tokens":0`, `"workload_id":"xyz"`, `"serving_overrides":{"dtype":"legacy"}`, `"batch":{"configurations":[{"samples":1},{"samples":1,"serving_overrides":{"max_num_seqs":8}}]}`, `"batch":{"configurations":[{"unused":1}]}`, `"batch":{"configurations":[{},{}],"repetitions":5001}`, `"serving_overrides":{"kv_cache_memory_bytes":"3GB"}`} {
		if _, e := parseRunRequest(anyData(t, `{"model_provider_id":1,`+k+"}")); e == nil {
			t.Fatal(k)
		}
	}
	p, e = parseRunRequest(anyData(t, `{"model_provider_id":9,"batch":{"configurations":[{"serving_overrides":{"max_num_seqs":4}},{"serving_overrides":{"max_num_seqs":null,"max_num_batched_tokens":64}}]}}`))
	if e == nil {
		t.Fatal("nullable override bypassed key consistency")
	}
	p, e = parseRunRequest(anyData(t, `{"model_provider_id":9,"serving_overrides":{"speculative_config":""}}`))
	if e != nil || p.manualAllowed() == nil {
		t.Fatal(p, e)
	}
}

func TestSignedJobsRequireMatchingModelOwnerProviderAndPhase(t *testing.T) {
	const secret = "local fixture"
	h := affinityHeaders(secret, 12, 8, "model")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("12:8:model"))
	if h.Get(tokenHeader) != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("changed Python signature")
	}
	r := httptest.NewRequest("POST", "/internal/model_benchmarks/jobs/12/v1/messages", nil)
	r.Header = h
	if p, ok := signedProvider(secret, r, 12, "model"); !ok || p != 8 {
		t.Fatal("valid token rejected")
	}
	if _, ok := signedProvider(secret, r, 12, "other"); ok {
		t.Fatal("cross-model replay")
	}
	for _, change := range []struct{ k, v string }{{jobHeader, "11"}, {providerHeader, "10"}, {phaseHeader, "unrelated"}, {tokenHeader, ""}} {
		copy := r.Clone(t.Context())
		copy.Header.Set(change.k, change.v)
		if _, ok := signedProvider(secret, copy, 12, "model"); ok {
			t.Fatal(change.k)
		}
	}
	mux := http.NewServeMux()
	a := &API{Secret: secret}
	a.Routes(mux)
	for _, path := range []string{"/internal/model_benchmarks/run", "/internal/model_benchmarks/limits", "/internal/model_benchmarks/jobs/1/cancel", "/internal/model_benchmarks/jobs/1/v1/messages"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"model"}`))
		mux.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatal(path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	r = httptest.NewRequest("POST", "/internal/model_benchmarks/jobs/12/v1/messages", strings.NewReader(`{"model":"model"}`))
	r.Header = h
	mux.ServeHTTP(rec, r)
	if rec.Code != 409 {
		t.Fatalf("signed inactive job %d", rec.Code)
	}
}

func TestNativeFrozenReplayAccountsEachInputInOriginalOrder(t *testing.T) {
	var nativeCalls, chatCalls int
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body data
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get(tokenHeader) != "private" || body["model"] != "model" || body["stream"] != true {
			t.Error("wrong private replay request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/messages":
			nativeCalls++
			if body["stream_options"] != nil {
				t.Error("OpenAI options leaked to native Messages")
			}
			fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9}}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"ok\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
		case "/v1/chat/completions":
			chatCalls++
			if sub(body, "stream_options", "include_usage") != true {
				t.Error("missing usage")
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"length\"}]}\n\ndata: {\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n")
		default:
			w.WriteHeader(404)
		}
	}))
	defer peer.Close()
	s := initialRun()
	s.Samples = 2
	s.Profile = "concurrent"
	s.Concurrency = 2
	h := make(http.Header)
	h.Set(tokenHeader, "private")
	rows := []data{anyData(t, `{"source_log_id":-2,"operation":"messages","body":{"messages":[]}}`), anyData(t, `{"source_log_id":-1,"body":{"max_tokens":4,"ignore_eos":true,"messages":[]}}`)}
	report, e := frozenReport(t.Context(), peer.URL, "model", h, s, rows, nil)
	if e != nil {
		t.Fatal(e)
	}
	metrics := obj(obj(arr(report["benchmarks"])[0])["metrics"])
	details := metrics["replay_samples"].([]data)
	if chatCalls != 1 || nativeCalls != 1 || details[0]["source_log_id"] != int64(-2) || details[0]["native_finish_reason"] != "end_turn" || details[1]["fixed_output_budget"] != int64(4) || details[1]["finish_reason"] != "length" || numeric(metrics["aggregate_output_tokens_per_second"]) <= 0 {
		t.Fatal(metrics)
	}
	if _, e := frozenReport(t.Context(), peer.URL, "model", h, s, []data{rows[0], rows[0]}, nil); e == nil {
		t.Fatal("duplicate input accepted")
	}
	for _, test := range []struct {
		reason        string
		tokens, limit int64
		terminal      bool
	}{{"stop", 1, 1, false}, {"length", 1, 2, true}, {"stop", -1, 3, true}, {"unexpected", 2, 3, true}} {
		p := replayParser{terminal: test.terminal, limit: test.limit, sample: replaySample{Reason: test.reason, Tokens: test.tokens}}
		if e := p.finish(); e == nil {
			t.Fatal(test)
		}
	}
}

func TestFrozenReplayCompletesAtTheTerminalEvent(t *testing.T) {
	for _, tc := range []struct {
		operation string
		events    []string
	}{
		{"chat/completions", []string{
			`{"choices":[{"finish_reason":"stop","delta":{"content":"ok"}}],"usage":{"completion_tokens":2}}`,
			"[DONE]",
		}},
		{"messages", []string{
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		}},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range tc.events {
					fmt.Fprintf(w, "data: %s\n\n", event)
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer peer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			sample, err := replayOne(ctx, peer.URL, "model", make(http.Header), data{
				"source_log_id": int64(1), "operation": tc.operation, "body": data{},
			}, false)
			if err != nil || sample.Tokens != 2 || sample.Reason != "stop" {
				t.Fatalf("completed stream: tokens=%d reason=%q err=%v", sample.Tokens, sample.Reason, err)
			}
		})
	}
}

func TestExternalGuideLLMPrivateScenarioCleanupAndCancellation(t *testing.T) {
	bin := t.TempDir()
	state := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FIXTURE_STATE", state)
	script := `#!/bin/sh
set -eu
[ "$1" = run ] && [ "$2" = --config ]
printf '%s' "$3" > "$FIXTURE_STATE/scenario"
if [ -n "${FIXTURE_WAIT:-}" ]; then
    sleep 120 &
    echo "$!" > "$FIXTURE_STATE/child.tmp"
    mv "$FIXTURE_STATE/child.tmp" "$FIXTURE_STATE/child"
    wait
else
    echo '{"benchmarks":[]}' > "${3%/*}/benchmarks.json"
fi
`
	if e := os.WriteFile(filepath.Join(bin, "guidellm"), []byte(script), 0700); e != nil {
		t.Fatal(e)
	}
	target := benchmarkTarget{target: target{Name: "m", Kind: "cloud"}, Credential: "fixture secret"}
	s := initialRun()
	out, e := guidellmReport(t.Context(), "https://example.invalid", target, nil, s)
	if e != nil || len(arr(out["benchmarks"])) != 0 {
		t.Fatal(out, e)
	}
	path, e := os.ReadFile(filepath.Join(state, "scenario"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(string(path)); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("credential-bearing private scenario retained")
	}
	t.Setenv("FIXTURE_WAIT", "yes")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := guidellmReport(ctx, "https://example.invalid", target, nil, s); done <- e }()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if _, e = os.Stat(filepath.Join(state, "child")); e == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	child, e := os.ReadFile(filepath.Join(state, "child"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = strconv.Atoi(strings.TrimSpace(string(child))); e != nil {
		t.Fatal(e)
	}
	path, e = os.ReadFile(filepath.Join(state, "scenario"))
	if e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(string(path))
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, e)
	}
	cancel()
	select {
	case e := <-done:
		if !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("GuideLLM subprocess group remained active")
	}
	if _, e = os.Stat(string(path)); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("cancelled scenario retained")
	}
}

func TestPrivateCredentialTransportAndServingArguments(t *testing.T) {
	for _, pair := range []struct {
		uri string
		ok  bool
	}{{"https://public.example/v1", true}, {"http://127.0.0.2/v1", true}, {"http://[::1]:80", true}, {"http://localhost.", true}, {"http://internal.example/v1", false}, {"https://user:pass@public.example", false}, {"//public.example", false}} {
		_, ok := secureTarget(pair.uri)
		if ok != pair.ok {
			t.Fatal(pair)
		}
	}
	out := applyOverrides(anyData(t, `{"dtype":"float16","extra_args":["--pipeline-parallel-size=4","--other","preserve","--hf-overrides","{}"]}`), anyData(t, `{"pipeline_parallel_size":2,"hf_overrides":{"safe":1}}`))
	args := arr(out["extra_args"])
	if !reflect.DeepEqual(args, []any{"--other", "preserve", "--pipeline-parallel-size", "2", "--hf-overrides", `{"safe":1}`}) {
		t.Fatal(out)
	}
	raw, _ := json.Marshal(safeObject(data{"nested": data{"Authorization": "secret", "X-Logos-Benchmark-Token": "private", "safe": 1}}))
	if bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("secret")) {
		t.Fatal(string(raw))
	}
}

func TestMeasuredProgressTracksOnlyFinishedSuccessfulStreams(t *testing.T) {
	for _, test := range []struct {
		name, wire string
		want       int
	}{
		{"complete", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"},\"finish_reason\":null}]}\n\ndata: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", 1},
		{"heartbeat", ": ping\n\n", 0}, {"unfinished", "data: [DONE]\n\n", 0}, {"error", "data: {\"error\":{\"code\":9}}\n\ndata: [DONE]\n\n", 0},
		{"native", "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "text/event-stream")
			calls := 0
			state := &sampleProgress{total: 1}
			w := &observedResponse{ResponseWriter: rec, state: state, completed: func() { calls++ }}
			for i := 0; i < len(test.wire); i += 3 {
				part := test.wire[i:min(len(test.wire), i+3)]
				n, e := w.Write([]byte(part))
				if e != nil || n != len(part) {
					t.Fatal(n, e)
				}
			}
			if state.completed != test.want || calls != test.want || rec.Body.String() != test.wire {
				t.Fatal(state.completed, calls, rec.Body.String())
			}
		})
	}
}

func TestGuideLLMScenarioKeepsTLSAndWorkerAffinityOnOneOrigin(t *testing.T) {
	s := initialRun()
	s.Profile = "concurrent"
	s.Concurrency = 3
	target := benchmarkTarget{target: target{Name: "m", Kind: "logosnode"}}
	h := affinityHeaders("local", 8, 15, "m")
	spec := obj(scenario("https://worker.example", target, h, s, "/private/report")["spec"])
	if spec["backend"] == nil || sub(spec, "backend", "verify") != true || sub(spec, "backend", "follow_redirects") != false || sub(spec, "backend", "validate_backend") != false || sub(spec, "profile", "streams") != 3 {
		t.Fatal(spec)
	}
	got := sub(spec, "backend", "extras", "headers").(map[string]string)
	if got[strings.ToLower(tokenHeader)] != h.Get(tokenHeader) || sub(spec, "backend", "api_key") != nil {
		t.Fatal("missing or misplaced local grant")
	}
	target.Kind, target.Credential = "cloud", "central-provider-key"
	spec = obj(scenario("https://provider.example", target, h, s, "/private/report")["spec"])
	if sub(spec, "backend", "api_key") != target.Credential || sub(spec, "backend", "extras", "headers") != nil || sub(spec, "backend", "verify") != true || sub(spec, "backend", "follow_redirects") != false {
		t.Fatal("incorrect private cloud transport")
	}
}

func TestBenchmarkFailurePreservesOnlyExplicitNightlyCapacityDenials(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  any
	}{
		{fmt.Errorf("configure lane: %w", refused{"nightly_gpu_budget", "node capacity unavailable"}), "nightly_gpu_budget"},
		{refused{"invalid_request", "invalid setting"}, nil},
		{errors.New("nightly_gpu_budget"), nil},
	} {
		failure := benchmarkFailure("model", "automatic", data{}, "safe diagnostic", tc.cause)
		if failure["reason_code"] != tc.want || failure["details"] != "safe diagnostic" {
			t.Fatal(failure)
		}
	}
}
