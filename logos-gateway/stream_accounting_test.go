package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNativeSplitZeroMetersCompleteAndDetachedStreams(t *testing.T) {
	db := sql.OpenDB(&priceStub{})
	t.Cleanup(func() { db.Close() })
	g := Gateway{db: db}
	d := deployment{dialect: fromMessages}
	for _, initial := range []string{`{"input_tokens":0,"output_tokens":0}`, `{"input_tokens":0,"cache_creation_input_tokens":0}`} {
		c := capture{eventStream: true}
		g.observe(t.Context(), d, &c, []byte(`{"type":"message_start","message":{"usage":`+initial+`}}`), &timing{}, time.Now())
		raw := g.observe(t.Context(), d, &c, []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":0}}`), &timing{}, time.Now())
		if !c.nothing || !c.final || string(objectOf(objectOf(raw)["usage"])["cost"]) != "0" {
			t.Fatalf("complete native usage: %+v, %s", c, raw)
		}
		c.estimate([]byte("prompt"))
		if !c.nothing || len(ledgerCounts(c)) > 0 {
			t.Fatalf("detaching changed measured native zero: %+v", c)
		}
	}
}

func TestPartialZeroDoesNotFinishDrainOrClearObservedWork(t *testing.T) {
	g := new(Gateway)
	for _, text := range []string{"hi", ""} {
		c := capture{eventStream: true}
		raw := []byte(`{"choices":[{"delta":{"content":"` + text + `"}}],"usage":{"prompt_tokens":0}}`)
		g.observe(t.Context(), deployment{}, &c, raw, &timing{}, time.Now())
		if c.nothing || c.final || len(ledgerCounts(c)) != 0 {
			t.Fatalf("partial zero presented as a completed measurement: %+v", c)
		}
		if text != "" {
			c.estimate([]byte("prompt"))
			if c.nothing || c.counts["usage_estimated"] != 1 || c.counts["completion_tokens"] != 1 {
				t.Fatalf("detached usage: %+v", c)
			}
		} else {
			g.observe(t.Context(), deployment{}, &c, []byte(`{"usage":{"prompt_tokens":8,"completion_tokens":2}}`), &timing{}, time.Now())
			if !c.final || c.nothing || c.counts["prompt_tokens"] != 8 || c.counts["completion_tokens"] != 2 {
				t.Fatalf("late usage: %+v", c)
			}
		}
	}
}

func TestNestedImageResponseWirePriceFollowsEnclosingEvent(t *testing.T) {
	db := sql.OpenDB(&priceStub{})
	t.Cleanup(func() { db.Close() })
	g := Gateway{db: db}
	d := deployment{images: &imageBilling{toolModel: 1}}
	large := strings.Repeat("x", jsonCaptureLimit+2000)
	for _, tc := range []struct {
		event string
		after bool
	}{
		{"response.failed", true}, {"response.failed", false},
		{"response.completed", true}, {"response.completed", false},
	} {
		response := `"response":{"output":[{"type":"message","text":"` + large + `"}],"usage":{"input_tokens":1000,"output_tokens":300}}`
		kind := `"type":"` + tc.event + `"`
		fields := kind + "," + response
		if tc.after {
			fields = response + "," + kind
		}
		src := readUpstream(t.Context(), strings.NewReader("data: {"+fields+"}\r\n\r\n"))
		w := httptest.NewRecorder()
		c := capture{}
		if err := g.stream(t.Context(), d, src, &streamWriter{w: w}, &c, &timing{}); err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Response struct {
				Output []struct{ Text string }
				Usage  map[string]json.RawMessage
			}
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(w.Body.String(), "data:"))), &payload); err != nil {
			t.Fatal(err)
		}
		success := tc.event == "response.completed"
		if success {
			if string(payload.Response.Usage["cost"]) != "0.3" || string(payload.Response.Usage["cost_currency"]) != `"USD"` {
				t.Fatalf("missing measured wire price: %v", payload.Response.Usage)
			}
		} else if payload.Response.Usage["cost"] != nil || payload.Response.Usage["cost_currency"] != nil {
			t.Fatalf("failed response includes a wire price: %v", payload.Response.Usage)
		}
		if len(payload.Response.Output) != 1 || payload.Response.Output[0].Text != large ||
			(c.providerError == "") != success || c.counts["prompt_tokens"] != 1000 || c.counts["completion_tokens"] != 300 {
			t.Fatalf("%s (type after response=%t): usage=%s, capture=%+v", tc.event, tc.after, payload.Response.Usage, c)
		}
	}
}

func TestLargeSuffixPreservesNestedUsageAndLateFailure(t *testing.T) {
	db := sql.OpenDB(&priceStub{})
	t.Cleanup(func() { db.Close() })
	g := Gateway{db: db}
	d := deployment{images: &imageBilling{toolModel: 1}}
	suffix := strings.Repeat("x", jsonCaptureLimit+2*chunkBytes)
	body := `{"response":{"usage":{"input_tokens":10,"output_tokens":2}},"padding":"` + suffix + `","type":"response.failed"}`
	w := httptest.NewRecorder()
	c := capture{}
	src := readUpstream(t.Context(), strings.NewReader("data: "+body+"\n\n"))
	if err := g.stream(t.Context(), d, src, &streamWriter{w: w}, &c, &timing{}); err != nil {
		t.Fatal(err)
	}
	payload := objectOf([]byte(strings.TrimSpace(strings.TrimPrefix(w.Body.String(), "data:"))))
	wire := objectOf(objectOf(payload["response"])["usage"])
	if textOf(payload["padding"]) != suffix || wire["cost"] != nil || wire["cost_currency"] != nil ||
		c.providerError == "" || c.counts["prompt_tokens"] != 10 || c.counts["completion_tokens"] != 2 {
		t.Fatalf("late failure: wire usage=%v, capture=%+v", wire, c)
	}
}
