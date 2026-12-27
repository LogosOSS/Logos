package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStatefulReferencesAndParameters(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{"previous_response_id":""}`, "'previous_response_id'"}, {`{"conversation":{}}`, "'conversation'"},
		{`{"input":["user",{"type":"item_reference"}]}`, "An input item of type 'item_reference'"},
		{`{"previous_response_id":null,"input":[{"type":"message","content":[{"type":"input_text","text":"hi"}]}]}`, ""},
		{`{"input":[[1,2],[3,4]]}`, ""},
	} {
		if got := statefulReference(parseObject([]byte(tc.raw))); got != tc.want {
			t.Errorf("ref %s: %q", tc.raw, got)
		}
	}
	raw := []byte(`{"output_config":{"effort":" LOW "},"reasoning":{"effort":"High"},"tools":[{"type":"image_generation"},{"type":"image_generation","model":"GPT-IMAGE-1"},{"type":"image_generation","model":"test"}]}`)
	obj := parseObject(raw)
	if reasoningEffort(obj) != "high" || !reflect.DeepEqual(imageModels(obj), []string{"gpt-image-1", "test"}) {
		t.Fatalf("unexpected effort or image tool models")
	}
}

func TestResponsesStreamNestedUsageWithoutChatSentinel(t *testing.T) {
	stub := &priceStub{}
	db := sql.OpenDB(stub)
	defer db.Close()
	g := Gateway{db: db}
	raw := strings.Join([]string{
		`event: response.created`, `data: {"type":"response.created","response":{"id":"r","service_tier":"flex"}}`, "",
		`event: response.output_text.delta`, `data: {"type":"response.output_text.delta","delta":"🙂hi"}`, "",
		`event: response.completed`, `data: {"type":"response.completed","response":{"id":"r","usage":{"input_tokens":100,"output_tokens":5,"input_tokens_details":{"cached_tokens":60},"total_tokens":105}}}`, "", "",
	}, "\n")
	rr := httptest.NewRecorder()
	state := capture{}
	times := timing{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := g.stream(ctx, deployment{}, readUpstream(ctx, strings.NewReader(raw)), &streamWriter{w: rr}, &state, &times); err != nil {
		t.Fatal(err)
	}
	if !state.final || !state.terminal || state.outputChars != 3 || times.first.IsZero() || state.tier != "flex" {
		t.Fatalf("state %+v first %v", state, times.first)
	}
	want := usage{"prompt_tokens": 100, "completion_tokens": 5, "prompt_cached_tokens": 60, "total_tokens": 105}
	if !reflect.DeepEqual(want, state.counts) {
		t.Fatalf("counts %v", state.counts)
	}
	var envelope struct {
		Type     string
		Response struct{ Usage map[string]json.RawMessage }
		Usage    json.RawMessage
	}
	for _, line := range strings.Split(rr.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &envelope); err != nil {
			t.Fatal(err)
		}
	}
	if envelope.Type != "response.completed" || envelope.Usage != nil || string(envelope.Response.Usage["cost"]) != "0.3" || string(envelope.Response.Usage["cost_currency"]) != `"USD"` || strings.Contains(rr.Body.String(), "[DONE]") {
		t.Fatalf("terminal envelope %+v", envelope)
	}
}

func TestResponsesFailureAndFirstToken(t *testing.T) {
	g := Gateway{}
	state := capture{}
	times := timing{}
	first := time.Unix(10, 0)
	second := first.Add(time.Second)
	g.observe(context.Background(), deployment{}, &state, []byte(`{"type":"response.created","response":{"status":"in_progress"}}`), &times, first)
	g.observe(context.Background(), deployment{}, &state, []byte(`{"type":"response.output_text.delta","delta":"first"}`), &times, second)
	g.observe(context.Background(), deployment{}, &state, []byte(`{"type":"response.failed","response":{"error":{"message":"provider interrupted"}}}`), &times, second.Add(time.Second))
	if !times.first.Equal(second) || !state.terminal || state.providerError != "provider interrupted" {
		t.Fatalf("%+v %+v", times, state)
	}
}

func TestEmbeddingsChargeOnlyReportedInput(t *testing.T) {
	db := sql.OpenDB(&priceStub{})
	defer db.Close()
	state := capture{}
	raw := []byte(`{"object":"list","data":[{"embedding":[0.125,0.25],"index":0,"object":"embedding"}],"usage":{"prompt_tokens":7,"total_tokens":7}}`)
	out := (&Gateway{db: db}).observe(context.Background(), deployment{}, &state, raw, &timing{}, time.Now())
	if state.counts["prompt_tokens"] != 7 || len(state.counts) != 2 || !strings.Contains(string(out), `"cost_currency":"USD"`) || !strings.Contains(string(out), `"embedding":[0.125,0.25]`) {
		t.Fatalf("counts %v response %s", state.counts, out)
	}
}
