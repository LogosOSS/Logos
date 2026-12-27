package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMultipartUsesOneAuthorizedModelAndPreservesFiles(t *testing.T) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	p, _ := w.CreateFormFile("file", "x.bin")
	content := []byte{0, 1, 254, 255}
	p.Write(content)
	w.WriteField("model", "catalog-alias")
	w.WriteField("language", "de")
	w.Close()
	fields, err := inferenceFields("audio/transcriptions", w.FormDataContentType(), b.Bytes())
	if err != nil || jsonText(fields["model"]) != "catalog-alias" {
		t.Fatal(fields, err)
	}
	r := httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	r.Header.Set("Content-Type", w.FormDataContentType())
	d := deployment{target: "https://unit.test/v1/audio/transcriptions", requestModel: "canonical"}
	raw, err := cloudRequest(r, "audio/transcriptions", fields, b.Bytes(), &d)
	if err != nil {
		t.Fatal(err)
	}
	rd := multipart.NewReader(bytes.NewReader(raw), w.Boundary())
	a, _ := rd.NextPart()
	file, _ := io.ReadAll(a)
	if a.FileName() != "x.bin" || !bytes.Equal(file, content) {
		t.Fatalf("file corrupted")
	}
	a, _ = rd.NextPart()
	val, _ := io.ReadAll(a)
	if string(val) != "canonical" {
		t.Fatalf("unauthorized form model %s", val)
	}
	b.Reset()
	w = multipart.NewWriter(&b)
	w.WriteField("model", "first")
	w.WriteField("model", "other")
	w.Close()
	if _, err = inferenceFields("audio/transcriptions", w.FormDataContentType(), b.Bytes()); err == nil {
		t.Fatal("accepted ambiguous form model")
	}
}
func TestCloudDialectEndpointsAndPayload(t *testing.T) {
	for _, tc := range []struct{ name, kind, endpoint, op, target, dialect string }{
		{"openai-messages", "openai", "", "messages", "/v1/chat/completions", fromChat},
		{"openai-count", "openai", "", "messages/count_tokens", "/v1/responses/input_tokens", countMessages},
		{"pinned-chat-count", "openai", "https://unit.test/custom/chat/completions", "messages/count_tokens", "/custom/responses/input_tokens", countMessages},
		{"native-count", "anthropic", "", "messages/count_tokens", "/v1/messages/count_tokens", countMessages},
		{"native-chat", "anthropic", "", "chat/completions", "/v1/messages", fromMessages},
		{"azure-native", "azure", "https://unit.test/openai/deployments/claude-unit/anthropic/v1/messages", "chat/completions", "/anthropic/v1/messages", fromMessages},
		{"azure-responses", "azure", "https://unit.test/openai/deployments/reason/responses", "messages", "/openai/responses", fromResponses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := deployment{base: "https://unit.test", cloudKind: tc.kind, endpoint: tc.endpoint, name: "model", secret: "provider-only"}
			if err := d.prepare(tc.op, "tag=1"); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/v1/"+tc.op+"?tag=1", nil)
			r.Header.Set("anthropic-beta", "sdk-test")
			body := []byte(`{"model":"alias","max_tokens":15,"system":"policy","messages":[{"role":"user","content":"hi"}]}`)
			result, err := cloudRequest(r, tc.op, parseObject(body), body, &d)
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(d.target)
			if u.Path != tc.target || d.dialect != tc.dialect || u.Query().Get("tag") != "1" {
				t.Fatalf("target=%s dialect=%s", d.target, d.dialect)
			}
			m := decodeDoc(result)
			if tc.name == "azure-native" && (m["model"] != "claude-unit" || d.headerName != "x-api-key" || d.extraHeaders.Get("anthropic-beta") != "sdk-test") {
				t.Fatalf("native credentials or deployment mismatch: %#v %#v", d, m)
			}
			if tc.name == "azure-responses" && (m["model"] != "reason" || m["instructions"] != "policy" || len(arr(m["input"])) != 1) {
				t.Fatal(m)
			}
			if tc.name == "openai-messages" && (len(arr(m["messages"])) != 2 || number(m["max_completion_tokens"]) != 15) {
				t.Fatal(m)
			}
		})
	}
}
func TestMessagesStreamingAccumulatesSeparateProviderUsage(t *testing.T) {
	g := new(Gateway)
	d := deployment{name: "model", dialect: fromMessages}
	raw := `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","model":"model","usage":{"input_tokens":13,"cache_read_input_tokens":4,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
	w := httptest.NewRecorder()
	c := capture{}
	tm := timing{}
	err := g.stream(t.Context(), d, readUpstream(t.Context(), strings.NewReader(raw)), &streamWriter{w: w}, &c, &tm)
	if err != nil || c.counts["prompt_tokens"] != 13 || c.counts["completion_tokens"] != 5 || c.counts["prompt_cached_tokens"] != 4 || tm.first.IsZero() {
		t.Fatalf("capture=%+v error=%v", c, err)
	}
	if strings.Contains(w.Body.String(), "event:") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatal(w.Body)
	}
	var count int
	for _, line := range strings.Split(w.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		m := decodeDoc([]byte(data))
		if u := obj(m["usage"]); u != nil {
			count++
			if number(u["prompt_tokens"]) != 17 || number(u["completion_tokens"]) != 5 {
				t.Fatal(u)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected a final usage frame, got %d", count)
	}
}
func TestDialectsKeepToolCallsAndUsageCost(t *testing.T) {
	body := []byte(`{"id":"msg_abc","model":"claude","type":"message","usage":{"input_tokens":10,"cache_read_input_tokens":3,"output_tokens":4,"cost":0.02,"cost_currency":"USD"},"content":[{"type":"tool_use","id":"call_1","name":"search","input":{"term":"abc"}}],"stop_reason":"tool_use"}`)
	chat := decodeDoc(translatedBody(deployment{dialect: fromMessages}, body))
	u := obj(chat["usage"])
	if chat["id"] != "chatcmpl-abc" || number(u["total_tokens"]) != 17 || u["cost_currency"] != "USD" {
		t.Fatal(chat)
	}
	raw, _ := json.Marshal(chat)
	back := decodeDoc(translatedBody(deployment{dialect: fromChat}, raw))
	if back["stop_reason"] != "tool_use" || obj(arr(back["content"])[0])["name"] != "search" {
		t.Fatal(back)
	}
}
