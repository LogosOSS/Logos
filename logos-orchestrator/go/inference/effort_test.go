package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"logos.local/gateway/effort"
	"logos.local/orchestrator/worker"
)

const effortRejection = `{"error":{"message":"Unsupported reasoning effort. Supported types are xhigh (default), medium, and low"}}`

func TestLocalEffortScale(t *testing.T) {
	for _, tc := range []struct{ text, in, want string }{
		{effortRejection, "high", "xhigh"}, {effortRejection, "medium", "medium"}, {effortRejection, "minimal", "low"},
		{effortRejection, "max", "xhigh"}, {effortRejection, "future", "xhigh"}, {effortRejection, "none", "none"},
		{"effort. Supported values are: high, medium, low", "xhigh", "high"},
		{"effort expected one of ('xhigh', 'high', 'low', 'off')", "medium", "high"},
		{"unsupported effort", "high", "high"}, {"effort supported levels: off", "low", "low"},
		{"unsupported format. supported values: low", "high", "high"},
	} {
		if got := effort.Rejection([]byte(tc.text)).Level(tc.in); got != tc.want {
			t.Errorf("%s -> %s, expected %s", tc.in, got, tc.want)
		}
	}
}

func TestLocalInferenceLearnsScaleOnlyForRejectedModel(t *testing.T) {
	var api API
	payload := map[string]any{"reasoning_effort": "high"}
	var rec requestRecord
	attempt := api.prepareEffort("Example", payload, &rec)
	calls := 0
	result, err := attempt.infer(func() (worker.Frame, error) {
		calls++
		if calls == 1 {
			if payload["reasoning_effort"] != "high" {
				t.Fatal(payload)
			}
			return worker.Frame{Success: true, Result: json.RawMessage(`{"status_code":500,"body":` + effortRejection + `}`)}, nil
		}
		if payload["reasoning_effort"] != "xhigh" {
			t.Fatal(payload)
		}
		return worker.Frame{Success: true, Result: json.RawMessage(`{"status_code":200,"body":{"text":"ok"}}`)}, nil
	})
	if err != nil || calls != 2 || rec.effort != "xhigh" || result.Status != 200 {
		t.Fatal(err, calls, rec, result)
	}
	template := map[string]any{"reasoning_effort": "minimal"}
	output := map[string]any{"effort": "high"}
	reasoning := map[string]any{"effort": "none"}
	next := map[string]any{"output_config": output, "chat_template_kwargs": template, "reasoning": reasoning, "reasoning_effort": "max"}
	api.prepareEffort("example", next, &rec)
	if output["effort"] != "xhigh" || template["reasoning_effort"] != "low" || next["reasoning_effort"] != "xhigh" || reasoning["effort"] != "none" || rec.effort != "low" {
		t.Fatal(next, rec)
	}
	untouched := map[string]any{"reasoning_effort": "high"}
	api.prepareEffort("other", untouched, &rec)
	if untouched["reasoning_effort"] != "high" || rec.effort != "high" {
		t.Fatal(untouched, rec)
	}
}

func TestLocalEffortRetryBoundAndErrorNormalization(t *testing.T) {
	for _, tc := range []struct {
		body          string
		status, calls int
		expected      string
	}{
		{effortRejection, 500, 2, "Unsupported reasoning effort"},
		{`"maximum context length exceeded"`, 400, 1, "context_length_exceeded"},
		{`{"error":{"message":"bad format","param":"messages"}}`, 500, 1, `"param":"messages"`},
	} {
		attempt := (&API{}).prepareEffort("example", map[string]any{"output_config": map[string]any{"effort": "high"}}, &requestRecord{})
		calls := 0
		result, err := attempt.infer(func() (worker.Frame, error) {
			calls++
			return worker.Frame{Success: true, Result: json.RawMessage(`{"status_code":500,"body":` + tc.body + `}`)}, nil
		})
		if err != nil || calls != tc.calls || result.Status != tc.status || !strings.Contains(string(result.Body), tc.expected) {
			t.Fatal(calls, result.Status, string(result.Body), err)
		}
	}
	for _, bad := range []worker.Frame{{}, {Success: true}} {
		if _, err := (&effortAttempt{}).infer(func() (worker.Frame, error) { return bad, nil }); err == nil {
			t.Fatal("accepted invalid worker response")
		}
	}
	status, body, _ := providerFailure(500, []byte("maximum context length exceeded"))
	if status != 400 || !strings.Contains(string(body), `"code":"context_length_exceeded"`) {
		t.Fatal(status, string(body))
	}
}

func TestInferenceDeadlineAndCancellation(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, worker.ErrOffline} {
		_, err := (&effortAttempt{}).infer(func() (worker.Frame, error) {
			return worker.Frame{}, fmt.Errorf("worker: %w", cause)
		})
		if !errors.Is(err, cause) {
			t.Errorf("got %v, want cause %v", err, cause)
		}
	}
	for _, tc := range []struct {
		code    int
		message string
		timeout bool
	}{
		{0, "Command timeout waiting for worker response", true},
		{0, "Worker TIMED OUT", true},
		{0, "context deadline exceeded", true},
		{504, "no reply", true},
		{400, "invalid timeout value", false},
		{502, "upstream failed", false},
		{0, "context canceled", false},
	} {
		_, err := (&effortAttempt{}).infer(func() (worker.Frame, error) {
			return worker.Frame{StatusCode: tc.code, Error: tc.message}, nil
		})
		if err == nil || errors.Is(err, context.DeadlineExceeded) != tc.timeout {
			t.Errorf("status %d, message %q: %v", tc.code, tc.message, err)
		}
	}
}

func TestStreamEffortAdaptationBeforeFirstEventOnly(t *testing.T) {
	for _, kind := range []string{"chunks", "final", "started", "unchanged", "no effort", "unrelated", "too large", "transport"} {
		t.Run(kind, func(t *testing.T) {
			value := "high"
			if kind == "unchanged" {
				value = "medium"
			}
			if kind == "no effort" {
				value = ""
			}
			payload := map[string]any{"reasoning": map[string]any{"effort": value}}
			attempt := (&API{}).prepareEffort("example", payload, &requestRecord{})
			var calls int
			var output strings.Builder
			err := attempt.stream(func(sink streamConsumer) error {
				calls++
				if calls == 2 {
					if output.Len() != 0 || payload["reasoning"].(map[string]any)["effort"] != "xhigh" {
						t.Fatal(output.String(), payload)
					}
					return sink([]byte("answer"), 200, "text/event-stream")
				}
				switch kind {
				case "started":
					if err := sink([]byte("prefix"), 200, "text/event-stream"); err != nil {
						return err
					}
				case "chunks":
					if err := sink([]byte(effortRejection[:9]), 400, "application/json"); err != nil {
						return err
					}
					return sink([]byte(effortRejection[9:]), 400, "application/json")
				case "unrelated":
					return sink([]byte("context length exceeded"), 500, "text/plain")
				case "too large":
					return sink(make([]byte, 1<<20+1), 400, "application/json")
				case "transport":
					return errors.New("disconnect")
				}
				return &worker.StreamError{Status: 400, Body: json.RawMessage(effortRejection)}
			}, func(data []byte, _ int, _ string) error { output.Write(data); return nil })
			if kind == "chunks" || kind == "final" {
				if err != nil || calls != 2 || output.String() != "answer" {
					t.Fatal(err, calls, output.String())
				}
				return
			}
			if err == nil || calls != 1 || (kind == "started") != (output.String() == "prefix") {
				t.Fatal(err, calls, output.String())
			}
			if kind == "unrelated" {
				var upstream *worker.StreamError
				if !errors.As(err, &upstream) {
					t.Fatal(err)
				}
				status, body, _ := providerFailure(upstream.Status, upstream.Body)
				if status != 400 || !strings.Contains(string(body), "context_length_exceeded") {
					t.Fatal(status, string(body))
				}
			}
		})
	}
}

func TestEffortRequiresModelAndScaleChange(t *testing.T) {
	var api API
	for _, tc := range []struct {
		name, value, expected string
		retry                 bool
	}{
		{"", "high", "high", false},
		{"example", "high", "xhigh", true},
		{"EXAMPLE", "high", "xhigh", false},
		{"other", "low", "low", false},
	} {
		rec := &requestRecord{}
		payload := map[string]any{"reasoning_effort": tc.value}
		attempt := api.prepareEffort(tc.name, payload, rec)
		if got := attempt.adapt([]byte(effortRejection)); got != tc.retry || rec.effort != tc.expected || payload["reasoning_effort"] != tc.expected {
			t.Fatalf("%q %q: retry=%v sent=%q", tc.name, tc.value, got, rec.effort)
		}
	}
	if api.scales.Load("") != nil {
		t.Fatal("unnamed model polluted the cache")
	}
}

func TestStreamRecordsFinalEffort(t *testing.T) {
	var api API
	var rec requestRecord
	p := map[string]any{"reasoning": map[string]any{"effort": "high", "summary": "auto"}}
	attempt := api.prepareEffort("example", p, &rec)
	var sent []string
	var received strings.Builder
	err := attempt.stream(func(sink streamConsumer) error {
		reasoning := p["reasoning"].(map[string]any)
		if reasoning["summary"] != "auto" {
			t.Fatal("lost sibling field")
		}
		sent = append(sent, reasoning["effort"].(string))
		if len(sent) == 1 {
			return sink([]byte(effortRejection), 400, "application/json")
		}
		return sink([]byte("data: [DONE]\n\n"), 200, "text/event-stream")
	}, func(data []byte, _ int, _ string) error { received.Write(data); return nil })
	if err != nil || strings.Join(sent, ",") != "high,xhigh" || rec.effort != "xhigh" || received.String() != "data: [DONE]\n\n" {
		t.Fatal(err, sent, rec.effort, received.String())
	}
	next := api.prepareEffort("example", map[string]any{"reasoning_effort": "high"}, &rec)
	if rec.effort != "xhigh" || !next.adapt([]byte("effort. supported levels: high, low")) || rec.effort != "high" {
		t.Fatal("replacement scale not applied")
	}
}
