package systemone

import (
	"context"
	"encoding/json"
	"fmt"
	"logos.local/orchestrator/internal/pythonjson"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const checkpoint = "autotrust/JEV-27B-VL"

type vector struct {
	Request  json.RawMessage
	Turns    map[string]map[string]any
	Response map[string]any
}

func reference(t testing.TB) vector {
	t.Helper()
	b, err := os.ReadFile("testdata/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vector
	if json.Unmarshal(b, &v) != nil {
		t.Fatal("invalid fixture")
	}
	return v
}

func modelReply(q map[string]any) json.RawMessage {
	ids := q["allowed_token_ids"].([]int)
	values := map[string]float64{}
	for i, x := range ids {
		values["token_id:"+strconv.Itoa(x)] = -(float64(i) + 0.1)
	}
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"logprobs": map[string]any{"top_logprobs": []any{values}}}}, "usage": map[string]int{"prompt_tokens": 13, "completion_tokens": 1}})
	return b
}
func equal(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if !equal(v, y[k]) {
				return false
			}
		}
		return true
	case float64:
		y, ok := b.(float64)
		return ok && math.Abs(x-y) < 1e-12
	default:
		return reflect.DeepEqual(a, b)
	}
}
func TestPythonPromptTokensAndCalibratedAnswers(t *testing.T) {
	v := reference(t)
	var calls atomic.Int32
	got, f := Answer(t.Context(), checkpoint, v.Request, func(_ context.Context, q map[string]any) (int, json.RawMessage) {
		k := strconv.Itoa(q["allowed_token_ids"].([]int)[0])
		wire, _ := json.Marshal(q)
		var plain map[string]any
		_ = json.Unmarshal(wire, &plain)
		if !reflect.DeepEqual(plain, v.Turns[k]) {
			t.Errorf("%v != %v", plain, v.Turns[k])
		}
		calls.Add(1)
		return 200, modelReply(q)
	})
	if f != nil {
		t.Fatal(f)
	}
	b, _ := json.Marshal(got)
	var output map[string]any
	_ = json.Unmarshal(b, &output)
	if !equal(output, v.Response) || calls.Load() != 3 {
		t.Error(got, v.Response, calls.Load())
	}
}

func TestChoiceOrderUnicodeAndPythonJSONNumbers(t *testing.T) {
	got, e := pythonjson.Format(json.RawMessage(`{"b":0e0,"a":[1.25,1e15,1e16,0.0000999,-0,1e-3,"ä<&\u2028\n"]}`), false)
	if e != nil || got != "{\"b\": 0.0, \"a\": [1.25, 1000000000000000.0, 1e+16, 9.99e-05, 0, 0.001, \"ä<&\u2028\\n\"]}" {
		t.Fatal(got, e)
	}
}
func TestDecisionValidatesAllQuestionsBeforeDispatch(t *testing.T) {
	for _, qs := range []string{`{}`, `{"x":{"type":"choice","criteria":{"one":null}}}`, `{"x":{"type":"score","criteria":[1,2]}}`, `{"q":{"type":"noul"},"x":{"type":"arbitrary"}}`} {
		_, f := Answer(t.Context(), checkpoint, []byte(`{"state":null,"questions":`+qs+`}`), func(context.Context, map[string]any) (int, json.RawMessage) {
			t.Error("dispatched before validation")
			return 200, nil
		})
		if f == nil || f.Status != 422 {
			t.Fatal(qs, f)
		}
	}
}
func TestMalformedProviderAnswersAndCancellation(t *testing.T) {
	one := []byte(`{"state":"q","questions":{"a":{"type":"noul"}}}`)
	for _, wire := range []string{"{}", `{"choices":[{"logprobs":{"top_logprobs":[{"token_id:99":-0.1}]}}]}`} {
		_, f := Answer(t.Context(), checkpoint, one, func(context.Context, map[string]any) (int, json.RawMessage) { return 200, []byte(wire) })
		if f == nil || f.Status != 502 {
			t.Fatal(wire, f)
		}
	}
	started := make(chan struct{})
	payload := []byte(`{"state":"q","questions":{"a":{"type":"noul"},"b":{"type":"choice","criteria":{"first":null,"second":null}}}}`)
	_, f := Answer(t.Context(), checkpoint, payload, func(ctx context.Context, p map[string]any) (int, json.RawMessage) {
		if strings.Contains(p["prompt"].(string), "[kind] noul") {
			<-started
			return 429, []byte(`{"error":{"message":"quota"}}`)
		}
		close(started)
		<-ctx.Done()
		return 499, nil
	})
	if f == nil || f.Status != 429 || !strings.Contains(fmt.Sprint(f.Body), "quota") {
		t.Fatal(f)
	}
}
