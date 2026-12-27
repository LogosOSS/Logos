package protocols

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestLocalRequestMatchesPythonVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/native.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Requests []struct{ Input, Expected map[string]any }
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for i, v := range vectors.Requests {
		PrepareLocal(Messages, v.Input)
		if !reflect.DeepEqual(v.Input, v.Expected) {
			t.Errorf("request %d = %#v; want %#v", i, v.Input, v.Expected)
		}
	}
	for _, path := range LocalOperations() {
		p := map[string]any{"stream": true}
		PrepareLocal(path, p)
		_, usage := p["stream_options"]
		if usage != (path == "v1/chat/completions" || path == "v1/completions") {
			t.Error(path, p)
		}
	}
	explicit := map[string]any{"stream": true, "stream_options": map[string]any{"custom": true}, "input": []any{}}
	PrepareLocal(Responses, explicit)
	if !reflect.DeepEqual(explicit["stream_options"], map[string]any{"custom": true}) {
		t.Fatal(explicit)
	}
}

func TestStatefulReferencesRequireExplicitHistory(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"previous_response_id":"","conversation":0}`, "previous_response_id"},
		{`{"previous_response_id":null,"conversation":{}}`, "conversation"},
		{`{"input":[42,{"type":"item_reference","id":"opaque"}]}`, "input item of type item_reference"},
		{`{"conversation":null,"input":[{"type":"message","content":"inlined"}]}`, ""},
	} {
		var p map[string]any
		if err := json.Unmarshal([]byte(tc.body), &p); err != nil {
			t.Fatal(err)
		}
		if got := StatefulReference(p); got != tc.want {
			t.Errorf("%s = %s; want %s", tc.body, got, tc.want)
		}
	}
}

func TestResponseUsageIsValidatedAtCompletion(t *testing.T) {
	raw := []byte(`{"response":{"service_tier":" Flex ","usage":"pending"}}`)
	start, err := Inspect(Responses, "response.created", raw)
	if err != nil || start.Tier != "flex" || start.Terminal || start.Usage != nil {
		t.Fatalf("unexpected provisional metadata: %+v, %v", start, err)
	}
	if _, err := Inspect(Responses, "response.completed", raw); err == nil {
		t.Fatal("terminal event accepted malformed usage")
	}
	if _, err := Inspect(Responses, "response.created", []byte(`{"response":"pending"}`)); err != nil {
		t.Fatalf("unrecognized optional metadata interrupted the stream: %v", err)
	}
}
