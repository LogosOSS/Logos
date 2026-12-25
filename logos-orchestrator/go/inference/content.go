package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/protocols"
)

func chars(value any) int {
	switch v := value.(type) {
	case string:
		if strings.HasPrefix(v, "data:") {
			return 0
		}
		return utf8.RuneCountInString(v)
	case []any:
		n := 0
		for _, item := range v {
			n += chars(item)
		}
		return n
	case map[string]any:
		n := 0
		for k, item := range v {
			switch k {
			case "b64_json", "data", "file", "file_data", "image_url", "source", "url":
				continue
			}
			n += chars(item)
		}
		return n
	}
	return 0
}
func promptEstimate(p map[string]any) int {
	total := 0
	for _, k := range []string{"messages", "system", "prompt", "input", "instructions", "tools"} {
		total += chars(p[k])
	}
	if total == 0 {
		return 0
	}
	return int(float64(total)/3.5) + 1
}
func requestWindow(p map[string]any) int {
	input := promptEstimate(p)
	if input == 0 {
		return 0
	}
	reserve := 20000
	for _, key := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		var value string
		switch n := p[key].(type) {
		case json.Number:
			value = n.String()
		case string:
			value = n
		}
		if n, err := strconv.Atoi(value); err == nil && n > 0 {
			reserve = n
			break
		}
	}
	input += 3000
	return input + min(reserve, math.MaxInt-input)
}

type tracking struct {
	// SQL records the first non-empty chunk. Scheduling tracks generated
	// content separately, so a role-only delta must not stop that clock.
	first                      *time.Time
	chunkAt                    time.Time
	deltas, outputCharacters   int64
	generatedCharacters        int64
	settledUsage, disconnected bool
	observation
	path        string
	eventName   string
	eventData   []byte
	nativeUsage map[string]json.RawMessage
	failed      bool
	pending     []byte
	terminal    bool
	full        bool
	text        strings.Builder
	truncated   bool
}

func (t *tracking) event(raw []byte) error {
	if protocols.Native(t.path) {
		return t.observeNative(raw)
	}
	var e struct {
		Usage   map[string]json.RawMessage `json:"usage"`
		Tier    json.RawMessage            `json:"service_tier"`
		Error   json.RawMessage            `json:"error"`
		Choices []struct {
			Message *struct {
				Content any `json:"content"`
			} `json:"message"`
			Delta struct {
				Content       string            `json:"content"`
				Tools         []json.RawMessage `json:"tool_calls"`
				Reasoning     string            `json:"reasoning_content"`
				ReasoningText string            `json:"reasoning"`
			} `json:"delta"`
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return err
	}
	if len(e.Error) > 0 && string(e.Error) != "null" {
		return errors.New("GPU worker returned a provider error")
	}
	if tier := billingcounts.ServiceTier(e.Tier); tier != "" {
		t.tier = tier
	}
	if e.Usage != nil {
		t.settledUsage = t.settledUsage || len(e.Usage) > 0
		counts := billingcounts.Normalize(e.Usage)
		if t.counts == nil {
			t.counts = billingcounts.Counts{}
		}
		for name, n := range counts {
			t.counts[name] = max(t.counts[name], n)
		}
		if billingcounts.ReportedZero(e.Usage, counts, false) {
			t.counts["total_tokens"] = 0
		}
	}
	for _, choice := range e.Choices {
		content := choice.Delta.Content + choice.Text
		size := int64(utf8.RuneCountInString(content))
		reasoning := utf8.RuneCountInString(choice.Delta.Reasoning) + utf8.RuneCountInString(choice.Delta.ReasoningText)
		t.generatedCharacters += size + int64(reasoning) + toolCharacters(choice.Delta.Tools)
		if choice.Message != nil {
			t.outputCharacters += textCharacters(choice.Message.Content) + int64(utf8.RuneCountInString(choice.Text))
		} else {
			t.outputCharacters += size
		}
		t.content(content, content != "" || len(choice.Delta.Tools) > 0 || reasoning > 0)
	}
	return nil
}
func (t *tracking) observeNative(raw []byte) error {
	event, err := protocols.Inspect(t.path, t.eventName, raw)
	if err != nil {
		return err
	}
	t.failed = t.failed || event.Failed
	t.terminal = t.terminal || event.Terminal
	if event.Tier != "" {
		t.tier = event.Tier
	}
	t.generatedCharacters += event.GeneratedCharacters
	if len(event.Usage) > 0 {
		t.settledUsage = t.settledUsage || !event.ProvisionalUsage
		if t.nativeUsage == nil {
			t.nativeUsage = make(map[string]json.RawMessage)
		}
		for name, count := range event.Usage {
			t.nativeUsage[name] = count
		}
		t.counts = billingcounts.Normalize(t.nativeUsage)
		if _, explicit := t.nativeUsage["total_tokens"]; !explicit {
			in, hasIn := billingcounts.TokenCount(t.nativeUsage["input_tokens"])
			out, hasOut := billingcounts.TokenCount(t.nativeUsage["output_tokens"])
			if hasIn && hasOut && in <= math.MaxInt64-out {
				t.counts["total_tokens"] = in + out
			}
		}
		if billingcounts.ReportedZero(t.nativeUsage, t.counts, false) {
			t.counts["total_tokens"] = 0
		}
	}
	t.content(event.Text, event.Content)
	t.outputCharacters += int64(utf8.RuneCountInString(event.Text))
	if len(event.Final) > 0 && string(event.Final) != "null" {
		// The terminal Responses object includes text already sent as deltas.
		t.outputCharacters = nativeCharacters(event.Final)
		if t.full {
			if len(event.Final) <= 10<<20 {
				t.response = event.Final
			} else {
				t.truncated = true
			}
		}
	}
	return nil
}
func (t *tracking) contentTime() *time.Time {
	at := t.chunkAt
	if at.IsZero() {
		at = time.Now()
	}
	return &at
}

func (t *tracking) content(text string, generated bool) {
	if generated {
		t.deltas++
	}
	if generated && t.first == nil {
		t.first = t.contentTime()
	}
	if t.full && len(text) > 0 && !t.truncated {
		if len(text) <= 10<<20-t.text.Len() {
			t.text.WriteString(text)
		} else {
			t.truncated = true
		}
	}
}
func (t *tracking) nativeLine(line []byte) error {
	if len(line) == 0 {
		if len(t.eventData) != 0 {
			if err := t.event(t.eventData); err != nil {
				return err
			}
		} else if protocols.FailureEvent(t.eventName) {
			t.failed = true
			t.terminal = true
		}
		t.eventName = ""
		t.eventData = t.eventData[:0]
		return nil
	}
	if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		t.eventName = string(bytes.TrimSpace(name))
		return nil
	}
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return nil
	}
	data = bytes.TrimPrefix(data, []byte(" "))
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		t.terminal = true
		return nil
	}
	if len(t.eventData)+len(data)+1 > 16<<20 {
		return errors.New("GPU event is too large")
	}
	if len(t.eventData) > 0 {
		t.eventData = append(t.eventData, '\n')
	}
	t.eventData = append(t.eventData, data...)
	return nil
}
func (t *tracking) feed(raw []byte) error {
	t.pending = append(t.pending, raw...)
	for {
		i := bytes.IndexByte(t.pending, '\n')
		if i < 0 {
			if len(t.pending) > 16<<20 {
				return errors.New("GPU event is too large")
			}
			return nil
		}
		if i > 16<<20 {
			return errors.New("GPU event is too large")
		}
		line := bytes.TrimSpace(t.pending[:i])
		t.pending = t.pending[i+1:]
		if protocols.Native(t.path) {
			if err := t.nativeLine(line); err != nil {
				return err
			}
			continue
		}
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if bytes.Equal(data, []byte("[DONE]")) {
			t.terminal = true
			continue
		}
		if len(data) > 0 {
			if err := t.event(data); err != nil {
				return err
			}
		}
	}
}

var errTerminalProviderEvent = errors.New("GPU worker reported a provider stream error")

func (t *tracking) finishEvent() error {
	if len(t.pending) > 0 {
		if err := t.feed([]byte{'\n'}); err != nil {
			return err
		}
	}
	if protocols.Native(t.path) {
		if err := t.nativeLine(nil); err != nil {
			return err
		}
	}
	return nil
}

func (t *tracking) end(ctx context.Context, transferErr error) error {
	// A client may close after receiving the protocol terminator but before
	// the worker sends its separate stream_end acknowledgement.
	clientClosedAfterTerminal := t.terminal && clientClosed(ctx, transferErr)
	if transferErr != nil && !clientClosedAfterTerminal {
		return transferErr
	}
	if err := t.finishEvent(); err != nil {
		return err
	}
	if t.full && t.response == nil {
		data := map[string]any{"content": t.text.String()}
		if !protocols.Native(t.path) || t.truncated {
			data["truncated"] = t.truncated
		}
		if len(t.nativeUsage) > 0 {
			if total, ok := t.counts["total_tokens"]; ok && t.nativeUsage["total_tokens"] == nil {
				t.nativeUsage["total_tokens"], _ = json.Marshal(total)
			}
			data["usage"] = t.nativeUsage
		}
		t.response, _ = json.Marshal(data)
	}
	if t.failed {
		return errTerminalProviderEvent
	}
	if !t.terminal {
		return errors.New("GPU stream ended without a final event")
	}
	return nil
}
