package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testSearchChatPath  = `/v1/search/chat/completions`
	testSearchChatInput = `"model":"logos-v-test","messages":[{"role":"user","content":"Find the docs"}]`
	testClientTools     = `"tools":[{"type":"function","function":{"name":"weather","parameters":{"type":"object"}}}]`
	testSearchCall      = `{"id":"call_search","type":"function","function":{"name":"logos_web_search","arguments":"{\"query\":\"Go & Python\"}"}}`
	testClientCall      = `{"id":"call_weather","type":"function","function":{"name":"weather","arguments":"{}"}}`
	testChatAnswer      = `{"id":"answer","object":"chat.completion","model":"logos-v-test","choices":[{"index":0,"message":{"role":"assistant","content":"Final answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`
	testChatStream      = `data: {"id":"answer","object":"chat.completion.chunk","model":"logos-v-test","choices":[{"index":0,"delta":{"role":"assistant","content":"Final "},"finish_reason":null}]}

data: {"id":"answer","object":"chat.completion.chunk","model":"logos-v-test","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}

data: {"id":"answer","object":"chat.completion.chunk","model":"logos-v-test","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}

data: [DONE]

`
)

func searchChatToolReply(call string) string {
	return `{"id":"lookup","object":"chat.completion","model":"logos-v-test","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[` + call + `]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`
}

type searchChatFixture struct {
	turns             []document
	lookups           int
	searchUnavailable bool
}

func (f *searchChatFixture) request(t *testing.T, method, path, key, body string, replies ...string) *httptest.ResponseRecorder {
	t.Helper()
	a, _ := newTestKeyAdmission(t, func(_ context.Context, secret string) (int64, error) {
		if secret != "caller" {
			return 0, sql.ErrNoRows
		}
		return 1, nil
	})
	proxy, err := orchestratorProxy("http://orchestrator.test")
	if err != nil {
		t.Fatal(err)
	}
	proxy.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer caller" {
			t.Errorf("wrong local route or missing credentials: %s %s", r.Method, r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		i := len(f.turns)
		f.turns = append(f.turns, decodeDoc(raw))
		if i == 0 && path != "/v1/chat/completions" && strings.Contains(string(raw), "logos_web_search") {
			if r.Header.Get("Accept") != "application/json" || r.Header.Get("Accept-Encoding") != "identity" {
				t.Error("buffered turn must request uncompressed JSON")
			}
		} else if r.Header.Get("Accept") != "text/event-stream" {
			t.Error("lost caller Accept header")
		}
		if i >= len(replies) {
			t.Errorf("unexpected model turn %d", i+1)
			return searchHTTPReply(500, `{}`), nil
		}
		reply := searchHTTPReply(200, replies[i])
		reply.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(replies[i], "data: ") {
			reply.Header.Set("Content-Type", "text/event-stream")
		}
		return reply, nil
	})
	mockSearchTransport(t, func(r *http.Request) (*http.Response, error) {
		f.lookups++
		if r.Method != "GET" || r.URL.Host != "html.duckduckgo.com" || r.URL.Query().Get("q") != "Go & Python" {
			t.Errorf("unexpected search request: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("search received caller credentials")
		}
		if f.searchUnavailable {
			return searchHTTPReply(503, ""), nil
		}
		return searchHTTPReply(200, searchPage), nil
	})
	g := Gateway{admission: a, local: proxy}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "text/event-stream")
	r.Header.Set("Cookie", "test=private")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestSearchChatRunsOneLookupAndReturnsAnswer(t *testing.T) {
	for _, tc := range []struct {
		path   string
		stream bool
	}{
		{testSearchChatPath, false},
		{"/openai/search/chat/completions", true},
		{"/openai/v1/search/chat/completions", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var f searchChatFixture
			body := `{` + testSearchChatInput + `,` + testClientTools + `,"tool_choice":"auto"`
			reply := testChatAnswer
			if tc.stream {
				body += `,"stream":true,"stream_options":{"include_usage":true}`
				reply = testChatStream
			}
			w := f.request(t, "POST", tc.path, "caller", body+`}`, searchChatToolReply(testSearchCall), reply)
			if w.Code != 200 || len(f.turns) != 2 || f.lookups != 1 {
				t.Fatalf("got %d model turns and %d lookups, HTTP %d: %s", len(f.turns), f.lookups, w.Code, w.Body)
			}
			first, second := f.turns[0], f.turns[1]
			if first["model"] != "logos-v-test" || second["model"] != first["model"] || first["stream"] != false || first["stream_options"] != nil {
				t.Fatalf("unexpected model or stream settings: %v", f.turns)
			}
			functions := map[string]document{}
			for _, tool := range arr(first["tools"]) {
				fn := obj(obj(tool)["function"])
				functions[str(fn["name"])] = fn
			}
			params := obj(functions["logos_web_search"]["parameters"])
			if len(functions) != 2 || functions["weather"] == nil || obj(obj(params["properties"])["query"])["type"] != "string" {
				t.Fatalf("unexpected tools: %v", first["tools"])
			}
			tools := arr(second["tools"])
			if len(tools) != 1 || obj(obj(tools[0])["function"])["name"] != "weather" {
				t.Fatalf("unexpected follow-up tools: %v", tools)
			}
			messages := arr(second["messages"])
			if len(messages) != 3 || obj(messages[0])["content"] != "Find the docs" || obj(messages[1])["role"] != "assistant" {
				t.Fatalf("lost chat history: %v", messages)
			}
			calls, result := arr(obj(messages[1])["tool_calls"]), obj(messages[2])
			if len(calls) != 1 || obj(calls[0])["id"] != "call_search" || result["role"] != "tool" ||
				result["tool_call_id"] != "call_search" || !strings.Contains(str(result["content"]), "Original description") {
				t.Fatalf("incorrect tool exchange: %v", messages)
			}
			if strings.Contains(w.Body.String(), "call_search") {
				t.Fatalf("exposed internal tool call: %s", w.Body)
			}
			if tc.stream {
				if second["stream"] != true || obj(second["stream_options"])["include_usage"] != true {
					t.Fatalf("lost stream settings: %v", second)
				}
				if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") || w.Body.String() != testChatStream {
					t.Fatalf("expected upstream answer stream, got %s", w.Body)
				}
			} else {
				choices := arr(decodeDoc(w.Body.Bytes())["choices"])
				if len(choices) != 1 || obj(obj(choices[0])["message"])["content"] != "Final answer" {
					t.Fatalf("invalid chat response: %s", w.Body)
				}
			}
		})
	}
}

func TestSearchChatStreamsDirectAnswerWithUsage(t *testing.T) {
	var f searchChatFixture
	body := `{` + testSearchChatInput + `,"stream":true,"stream_options":{"include_usage":true}}`
	w := f.request(t, "POST", testSearchChatPath, "caller", body, testChatAnswer)
	if w.Code != 200 || len(f.turns) != 1 || f.lookups != 0 || f.turns[0]["stream"] != false || f.turns[0]["stream_options"] != nil {
		t.Fatalf("expected a single buffered model turn: %v %d %s", f.turns, w.Code, w.Body)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") || !strings.HasSuffix(strings.TrimSpace(w.Body.String()), "data: [DONE]") {
		t.Fatalf("incomplete chat stream: %s", w.Body)
	}
	var answer, finish string
	var usage document
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		chunk := decodeDoc([]byte(strings.TrimPrefix(line, "data: ")))
		if choices := arr(chunk["choices"]); len(choices) > 0 {
			choice := obj(choices[0])
			answer += str(obj(choice["delta"])["content"])
			if reason := str(choice["finish_reason"]); reason != "" {
				finish = reason
			}
		} else if obj(chunk["usage"]) != nil {
			usage = obj(chunk["usage"])
		}
	}
	if answer != "Final answer" || finish != "stop" || number(usage["total_tokens"]) != 6 {
		t.Fatalf("missing content, finish reason, or usage: %s", w.Body)
	}
}

func TestSearchChatNativeMessagesFollowUpWithoutClientTools(t *testing.T) {
	var f searchChatFixture
	body := `{` + testSearchChatInput + `,"parallel_tool_calls":false}`
	w := f.request(t, "POST", testSearchChatPath, "caller", body, searchChatToolReply(testSearchCall), testChatAnswer)
	if w.Code != 200 || len(f.turns) != 2 || f.lookups != 1 {
		t.Fatalf("unexpected model turns: %v %d %s", f.turns, w.Code, w.Body)
	}
	d := deployment{cloudKind: "anthropic", base: "https://provider.test"}
	if err := d.prepare("chat/completions", ""); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(f.turns[1])
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	native, err := cloudRequest(r, "chat/completions", parseObject(raw), raw, &d)
	if err != nil {
		t.Fatal(err)
	}
	m := decodeDoc(native)
	tools := arr(m["tools"])
	if len(tools) != 1 || obj(tools[0])["name"] != chatSearchName || compactValue(m["tool_choice"]) != `{"type":"none"}` {
		t.Fatalf("expected a declared but disabled search tool: %s", native)
	}
	history := compactValue(m["messages"])
	if !strings.Contains(history, `"type":"tool_use"`) || !strings.Contains(history, `"tool_use_id":"call_search"`) {
		t.Fatalf("missing native search exchange: %s", history)
	}
}

func TestSearchChatAcceptsDirectAnswerWithoutLookup(t *testing.T) {
	var f searchChatFixture
	w := f.request(t, "POST", testSearchChatPath, "caller", `{`+testSearchChatInput+`}`, testChatAnswer)
	if w.Code != 200 || len(f.turns) != 1 || f.lookups != 0 || !strings.Contains(w.Body.String(), "Final answer") {
		t.Fatalf("unexpected direct reply: %d %s", w.Code, w.Body)
	}
	tools := arr(f.turns[0]["tools"])
	if len(tools) != 1 || obj(obj(tools[0])["function"])["name"] != "logos_web_search" {
		t.Fatalf("expected just the search tool: %v", tools)
	}
}

func TestSearchChatLeavesClientToolCallsToCaller(t *testing.T) {
	for _, stream := range []bool{false, true} {
		var f searchChatFixture
		body := fmt.Sprintf(`{%s,%s,"stream":%t}`, testSearchChatInput, testClientTools, stream)
		w := f.request(t, "POST", testSearchChatPath, "caller", body, searchChatToolReply(testClientCall))
		if w.Code != 200 || len(f.turns) != 1 || f.lookups != 0 {
			t.Fatalf("unexpected client tool handling: %d %s", w.Code, w.Body)
		}
		var calls []any
		for line := range strings.SplitSeq(w.Body.String(), "\n") {
			choices := arr(decodeDoc([]byte(strings.TrimPrefix(line, "data: ")))["choices"])
			if len(choices) == 0 {
				continue
			}
			choice := obj(choices[0])
			msg := obj(choice["message"])
			if stream {
				msg = obj(choice["delta"])
			}
			calls = append(calls, arr(msg["tool_calls"])...)
		}
		if len(calls) == 0 || obj(calls[0])["id"] != "call_weather" || obj(obj(calls[0])["function"])["name"] != "weather" {
			t.Fatalf("lost client tool call: %s", w.Body)
		}
		if stream && obj(calls[0])["index"] != json.Number("0") {
			t.Fatalf("missing streamed call index: %s", w.Body)
		}
	}
}

func TestSearchChatRequiresOptInAndAutomaticSelection(t *testing.T) {
	for _, tc := range []struct{ path, choice string }{
		{"/v1/chat/completions", `"auto"`},
		{testSearchChatPath, `"none"`},
		{testSearchChatPath, `{"type":"function","function":{"name":"weather"}}`},
	} {
		var f searchChatFixture
		body := fmt.Sprintf(`{%s,%s,"tool_choice":%s}`, testSearchChatInput, testClientTools, tc.choice)
		w := f.request(t, "POST", tc.path, "caller", body, testChatAnswer)
		if w.Code != 200 || len(f.turns) != 1 || f.lookups != 0 || !strings.Contains(w.Body.String(), "Final answer") {
			t.Fatalf("unexpected handling of %s %s: %v %d %s", tc.path, tc.choice, f.turns, w.Code, w.Body)
		}
		input := decodeDoc([]byte(body))
		for _, field := range []string{"tools", "tool_choice"} {
			if compactValue(f.turns[0][field]) != compactValue(input[field]) {
				t.Errorf("modified %s in %s request: %v", field, tc.path, f.turns[0])
			}
		}
	}
}

func TestSearchChatRejectsInvalidRequestsBeforeModelOrLookup(t *testing.T) {
	const valid = `{` + testSearchChatInput + `}`
	for _, tc := range []struct {
		method, key, body string
		status            int
	}{
		{"POST", "", valid, 401},
		{"POST", "invalid", valid, 401},
		{"GET", "caller", "", 405},
		{"POST", "caller", `{`, 400},
		{"POST", "caller", `{"model":"logos-v-test","messages":[]}`, 400},
		{"POST", "caller", `{` + testSearchChatInput + `,"n":2}`, 400},
		{"POST", "caller", `{` + testSearchChatInput + `,"tools":{}}`, 400},
		{"POST", "caller", `{` + testSearchChatInput + `,` + strings.Replace(testClientTools, "weather", "logos_web_search", 1) + `}`, 400},
	} {
		var f searchChatFixture
		w := f.request(t, tc.method, testSearchChatPath, tc.key, tc.body)
		if w.Code != tc.status || len(f.turns) != 0 || f.lookups != 0 {
			t.Errorf("%s %s: want %d without upstream requests, got %d: %s", tc.method, tc.body, tc.status, w.Code, w.Body)
		}
	}
}

func TestSearchChatLimitsParallelCalls(t *testing.T) {
	const body = `{` + testSearchChatInput + `,` + testClientTools + `}`
	for _, tc := range []struct {
		second  string
		lookups int
		want    string
	}{
		{strings.Replace(testSearchCall, "call_search", "call_other", 1), 1, "Final answer"},
		{testClientCall, 0, "call_weather"},
	} {
		var f searchChatFixture
		w := f.request(t, "POST", testSearchChatPath, "caller", body, searchChatToolReply(testSearchCall+","+tc.second), testChatAnswer)
		if w.Code != 200 || f.lookups != tc.lookups || len(f.turns) != 1+tc.lookups || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), "call_search") {
			t.Fatalf("unexpected parallel calls: %v %d %s", f.turns, w.Code, w.Body)
		}
		if f.lookups == 1 && strings.Contains(compactValue(f.turns[1]), "call_other") {
			t.Error("forwarded an unresolved tool call")
		}
	}
}

func TestSearchChatStopsOnInvalidReplyOrUnavailableSearch(t *testing.T) {
	for _, tc := range []struct {
		reply           string
		status, lookups int
	}{
		{`{"choices":[]}`, 502, 0},
		{searchChatToolReply(strings.Replace(testSearchCall, "Go & Python", " ", 1)), 502, 0},
		{searchChatToolReply(strings.Replace(testSearchCall, "call_search", "", 1)), 502, 0},
		{searchChatToolReply(testSearchCall), 503, 1},
	} {
		f := searchChatFixture{searchUnavailable: true}
		w := f.request(t, "POST", testSearchChatPath, "caller", `{`+testSearchChatInput+`}`, tc.reply)
		if w.Code != tc.status || len(f.turns) != 1 || f.lookups != tc.lookups {
			t.Fatalf("unexpected error handling: %v %d %s", f.turns, w.Code, w.Body)
		}
	}
}
