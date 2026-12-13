package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type pendingFunction struct {
	id, name  string
	arguments strings.Builder
}
type dialectStream struct {
	pending               map[string]*pendingFunction
	functionOrder         []string
	functionBytes         int64
	d                     deployment
	dst                   *streamWriter
	started, closed, tool bool
	id, model, reason     string
	stamp                 int64
	index                 map[string]int
	usage                 document
}

func newDialectStream(d deployment, dst *streamWriter) *dialectStream {
	return &dialectStream{d: d, dst: dst, model: d.name, index: map[string]int{}, usage: document{}, stamp: time.Now().Unix()}
}
func (s *dialectStream) event(name string, data document) {
	var out bytes.Buffer
	if name != "" {
		out.WriteString("event: ")
		out.WriteString(name)
		out.WriteByte('\n')
		data["type"] = name
	}
	b, _ := json.Marshal(data)
	out.WriteString("data: ")
	out.Write(b)
	out.WriteString("\n\n")
	s.dst.write(out.Bytes(), true)
}
func (s *dialectStream) chat(delta document, reason any) {
	s.event("", document{"id": s.id, "model": s.model, "created": s.stamp, "object": "chat.completion.chunk", "choices": []any{document{"index": 0, "delta": delta, "finish_reason": reason}}})
}
func (s *dialectStream) start(m document) {
	if s.started {
		return
	}
	s.started = true
	s.model = firstText(m["model"], s.model)
	if s.d.dialect == fromMessages {
		s.id = prefixedID(str(m["id"]), "chatcmpl-")
		s.chat(document{"role": "assistant", "content": ""}, nil)
		return
	}
	s.id = prefixedID(str(m["id"]), "msg_")
	msg := document{"id": s.id, "role": "assistant", "type": "message", "model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": messageUsage(s.usage)}
	s.event("message_start", document{"message": msg})
}
func (s *dialectStream) block(key string, body document) int {
	if idx, ok := s.index[key]; ok {
		return idx
	}
	idx := len(s.index)
	s.index[key] = idx
	s.event("content_block_start", document{"index": idx, "content_block": body})
	return idx
}
func (s *dialectStream) text(value string) {
	if value == "" {
		return
	}
	idx := s.block("text", textPart(""))
	s.event("content_block_delta", document{"index": idx, "delta": document{"type": "text_delta", "text": value}})
}
func (s *dialectStream) function(key, id, name, fragment string) {
	s.tool = true
	if s.pending == nil {
		s.pending = make(map[string]*pendingFunction)
	}
	p := s.pending[key]
	if p == nil {
		p = &pendingFunction{}
		s.pending[key] = p
		s.functionOrder = append(s.functionOrder, key)
	}
	if id != "" {
		p.id = id
	}
	if name != "" {
		p.name = name
	}
	s.functionBytes += int64(len(fragment))
	if s.functionBytes > limit {
		s.closed = true
		s.event("error", document{"error": document{"type": "api_error", "message": "Provider tool arguments exceed response limit"}})
		return
	}
	p.arguments.WriteString(fragment)
}
func (s *dialectStream) finish() {
	if s.closed || !s.started {
		return
	}
	s.closed = true
	if s.d.dialect == fromMessages {
		s.chat(document{}, chatReason(s.reason, s.tool))
		{
			s.event("", document{"id": s.id, "model": s.model, "object": "chat.completion.chunk", "created": s.stamp, "choices": []any{}, "usage": completionUsage(s.usage)})
		}
		s.dst.write([]byte("data: [DONE]\n\n"), true)
		return
	}
	for i := 0; i < len(s.index); i++ {
		s.event("content_block_stop", document{"index": i})
	}
	for _, key := range s.functionOrder {
		p := s.pending[key]
		idx := s.block("tool-"+key, document{"type": "tool_use", "id": p.id, "name": p.name, "input": document{}})
		if p.arguments.Len() > 0 {
			s.event("content_block_delta", document{"index": idx, "delta": document{"type": "input_json_delta", "partial_json": p.arguments.String()}})
		}
		s.event("content_block_stop", document{"index": idx})
	}
	s.event("message_delta", document{"delta": document{"stop_reason": endReason(s.reason, s.tool), "stop_sequence": nil}, "usage": messageUsage(s.usage)})
	s.event("message_stop", document{})
}
func (s *dialectStream) frame(body []byte, eventType string) {
	if s.closed {
		return
	}
	m := decodeDoc(body)
	if m == nil {
		return
	}
	typ := firstText(m["type"], eventType)
	if typ == "error" || typ == "response.failed" || m["error"] != nil {
		raw := m
		if response := obj(m["response"]); response != nil {
			raw = response
		}
		e := obj(raw["error"])
		msg := firstText(e["message"], raw["error"], raw["message"], "upstream stream error")
		s.fail(firstText(e["type"], "api_error"), msg)
		return
	}
	if s.d.dialect == fromMessages {
		if typ == "message_start" {
			start := obj(m["message"])
			copyParams(s.usage, obj(start["usage"]), "input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "output_tokens")
			s.start(start)
			return
		}
		if !s.started && typ == "ping" {
			return
		}
		s.start(m)
		idx := strconv.FormatInt(number(m["index"]), 10)
		b := obj(m["content_block"])
		delta := obj(m["delta"])
		switch typ {
		case "content_block_start":
			switch b["type"] {
			case "tool_use":
				s.tool = true
				pos := len(s.index)
				s.index[idx] = pos
				s.chat(document{"tool_calls": []any{document{"index": pos, "id": b["id"], "type": "function", "function": document{"name": b["name"], "arguments": ""}}}}, nil)
			case "text":
				if txt := str(b["text"]); txt != "" {
					s.chat(document{"content": txt}, nil)
				}
			}
		case "content_block_delta":
			switch delta["type"] {
			case "text_delta":
				s.chat(document{"content": delta["text"]}, nil)
			case "input_json_delta":
				if pos, ok := s.index[idx]; ok {
					s.chat(document{"tool_calls": []any{document{"index": pos, "function": document{"arguments": delta["partial_json"]}}}}, nil)
				}
			}
		case "message_delta":
			s.reason = str(delta["stop_reason"])
			for k, v := range obj(m["usage"]) {
				s.usage[k] = v
			}
		case "message_stop":
			s.finish()
		}
		return
	}
	response := obj(m["response"])
	if response != nil {
		s.start(response)
	} else {
		s.start(m)
	}
	if s.d.dialect == fromResponses {
		idx := strconv.FormatInt(number(m["output_index"]), 10)
		item := obj(m["item"])
		switch typ {
		case "response.output_text.delta", "response.refusal.delta":
			s.text(str(m["delta"]))
		case "response.output_item.added":
			if item["type"] == "function_call" {
				s.function(idx, firstText(item["call_id"], item["id"]), str(item["name"]), str(item["arguments"]))
			}
		case "response.function_call_arguments.delta":
			// item_id identifies the output item, not the call used by the next tool result.
			s.function(idx, "", "", str(m["delta"]))
		case "response.completed", "response.incomplete":
			if response["status"] == "incomplete" {
				s.reason = "length"
			}
			s.usage = obj(response["usage"])
			s.finish()
		}
		return
	}
	if u := obj(m["usage"]); len(u) > 0 {
		s.usage = u
	}
	for _, v := range arr(m["choices"]) {
		choice := obj(v)
		if number(choice["index"]) != 0 {
			continue
		}
		if reason := str(choice["finish_reason"]); reason != "" {
			s.reason = reason
		}
		delta := obj(choice["delta"])
		s.text(firstText(plain(delta["content"], ""), delta["refusal"]))
		for _, call := range arr(delta["tool_calls"]) {
			c := obj(call)
			f := obj(c["function"])
			s.function(strconv.FormatInt(number(c["index"]), 10), str(c["id"]), str(f["name"]), str(f["arguments"]))
		}
	}
}

func (s *dialectStream) fail(kind, msg string) {
	if s.closed {
		return
	}
	s.closed = true
	e := document{"type": kind, "message": msg}
	if s.d.dialect == fromMessages {
		s.event("", document{"error": e})
		s.dst.write([]byte("data: [DONE]\n\n"), true)
		return
	}
	for i := 0; i < len(s.index); i++ {
		s.event("content_block_stop", document{"index": i})
	}
	s.event("error", document{"error": e})
}
