package main

import (
	"bufio"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// The existing Python compatibility tests can exercise these Go conversions
// directly through benchmarks/gateway_replay/dialect_reference.py.
func TestDialectCompatibilityBridge(t *testing.T) {
	if os.Getenv("LOGOS_DIALECT_TEST_BRIDGE") != "1" {
		t.Skip("cross-language test driver")
	}
	rd := bufio.NewScanner(os.Stdin)
	rd.Buffer(make([]byte, 8192), 16<<20)
	encoder := json.NewEncoder(os.Stdout)
	for rd.Scan() {
		var q struct {
			Operation, Model, Endpoint, Stream, Failure string
			Input                                       document
			Final                                       bool
		}
		decoder := json.NewDecoder(strings.NewReader(rd.Text()))
		decoder.UseNumber()
		if err := decoder.Decode(&q); err != nil {
			t.Fatal(err)
		}
		var answer any
		switch q.Operation {
		case "search_history":
			answer = historyForSearch(q.Input["messages"])
		case "search_stream_rest":
			w := httptest.NewRecorder()
			s := newDialectStream(deployment{}, &streamWriter{w: w})
			s.searchAnswer(q.Input)
			answer = w.Body.String()
		case "to_messages":
			answer = toMessages(q.Input)
		case "to_responses", "to_chat_completions":
			endpoint, err := url.Parse(q.Endpoint)
			if err != nil {
				t.Fatal(err)
			}
			model := firstText(q.Model, q.Input["model"])
			request := fromMessageRequest(q.Input, q.Operation == "to_responses", model, endpoint)
			// The reference adds stream_options in its HTTP executor, after translation.
			delete(request, "stream_options")
			answer = request
		case "from_message", "from_chat_completion", "from_response":
			d := map[string]string{"from_message": fromMessages, "from_chat_completion": fromChat, "from_response": fromResponses}
			answer = translateReply(deployment{dialect: d[q.Operation], name: q.Model}, q.Input)
		default:
			dialect := map[string]string{"MessagesStreamTranslator": fromMessages, "ChatCompletionsStreamTranslator": fromChat, "ResponsesStreamTranslator": fromResponses}[q.Operation]
			if dialect == "" {
				t.Fatalf("unknown operation %q", q.Operation)
			}
			w := httptest.NewRecorder()
			s := newDialectStream(deployment{dialect: dialect, name: q.Model}, &streamWriter{w: w})
			for _, block := range strings.Split(strings.ReplaceAll(q.Stream, "\r\n", "\n"), "\n\n") {
				kind := ""
				for _, l := range strings.Split(block, "\n") {
					if v, ok := strings.CutPrefix(l, "event:"); ok {
						kind = strings.TrimSpace(v)
					}
					if v, ok := strings.CutPrefix(l, "data:"); ok {
						v = strings.TrimSpace(v)
						if v == "[DONE]" {
							s.finish()
						} else {
							s.frame([]byte(v), kind)
						}
					}
				}
			}
			if q.Failure != "" {
				s.fail("api_error", q.Failure)
			}
			if q.Final {
				s.finish()
			}
			answer = w.Body.String()
		}
		if err := encoder.Encode(answer); err != nil {
			t.Fatal(err)
		}
	}
	if err := rd.Err(); err != nil {
		t.Fatal(err)
	}
}
