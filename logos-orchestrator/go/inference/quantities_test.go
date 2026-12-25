package inference

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLocalUsageIncludesRequestAndDeliveredCharacters(t *testing.T) {
	for _, tc := range []struct {
		name, path, input, reply string
	}{
		{
			"chat", "v1/chat/completions",
			`{"messages":[{"role":"user","content":"Hi"}]}`,
			`{"choices":[{"message":{"content":"ä!"},"delta":{"content":"duplicate"}}],"usage":{"prompt_tokens":7,"billed_requests":99}}`,
		},
		{
			"chat stream", "v1/chat/completions",
			`{"messages":[{"role":"user","content":[{"type":"text","text":"Hi"}]}]}`,
			`data: {"choices":[{"delta":{"content":"ä"}}]}

data: {"choices":[{"delta":{"content":"!"}}]}

data: {"choices":[],"usage":{"prompt_tokens":7}}

data: [DONE]
`,
		},
		{
			"legacy", "v1/completions", `{"prompt":"Hi"}`,
			`{"choices":[{"text":"ä!"}],"usage":{"prompt_tokens":7}}`,
		},
		{
			"messages", "v1/messages", `{"messages":[{"content":"Hi"}]}`,
			`{"content":[{"type":"text","text":"ä!"},{"type":"tool_use","name":"ignore"}],"usage":{"input_tokens":7}}`,
		},
		{
			"responses stream", "v1/responses",
			`{"input":[{"role":"user","content":[{"type":"input_text","text":"Hi"}]}]}`,
			`data: {"type":"response.output_text.delta","delta":"ä!"}

data: {"type":"response.completed","response":{"output":[{"content":[{"type":"output_text","text":"ä!"}]}],"usage":{"input_tokens":7}}}

`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request map[string]any
			if err := json.Unmarshal([]byte(tc.input), &request); err != nil {
				t.Fatal(err)
			}
			tr := tracking{path: tc.path}
			if strings.HasPrefix(tc.reply, "data:") {
				if err := tr.feed([]byte(tc.reply)); err != nil {
					t.Fatal(err)
				}
				if err := tr.end(t.Context(), nil); err != nil {
					t.Fatal(err)
				}
			} else if err := tr.reply([]byte(tc.reply)); err != nil {
				t.Fatal(err)
			}
			tr.addQuantities(request)
			if tr.counts["prompt_tokens"] != 7 || tr.counts["billed_requests"] != 1 ||
				tr.counts["billed_input_characters"] != 2 || tr.counts["billed_output_characters"] != 2 {
				t.Fatalf("unexpected usage: %v", tr.counts)
			}
			if len(tr.response) != 0 || tr.text.Len() != 0 {
				t.Fatal("billing-only request retained response text")
			}
		})
	}
}
