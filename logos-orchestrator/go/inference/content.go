package inference

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"logos.local/gateway/billingcounts"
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
func requestWindow(p map[string]any) int {
	total := 0
	for _, k := range []string{"messages", "system", "prompt", "input", "instructions", "tools"} {
		total += chars(p[k])
	}
	if total == 0 {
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
	return int(float64(total)/3.5) + 1 + reserve + 3000
}

type tracking struct {
	observation
	pending   []byte
	terminal  bool
	full      bool
	text      strings.Builder
	truncated bool
}

func (t *tracking) event(raw []byte) error {
	var e struct {
		Usage   map[string]json.RawMessage `json:"usage"`
		Tier    string                     `json:"service_tier"`
		Error   json.RawMessage            `json:"error"`
		Choices []struct {
			Delta struct {
				Content   string          `json:"content"`
				Tools     json.RawMessage `json:"tool_calls"`
				Reasoning string          `json:"reasoning_content"`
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
	if e.Tier != "" {
		t.tier = e.Tier
	}
	if e.Usage != nil {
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
		if (content != "" || len(choice.Delta.Tools) > 2 || choice.Delta.Reasoning != "") && t.first == nil {
			now := time.Now()
			t.first = &now
		}
		if t.full && len(content) > 0 && !t.truncated {
			if t.text.Len()+len(content) <= 10<<20 {
				t.text.WriteString(content)
			} else {
				t.truncated = true
			}
		}
	}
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
		line := bytes.TrimSpace(t.pending[:i])
		t.pending = t.pending[i+1:]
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
func (t *tracking) end() error {
	if len(t.pending) > 0 {
		if err := t.feed([]byte{'\n'}); err != nil {
			return err
		}
	}
	if t.full {
		t.response, _ = json.Marshal(map[string]any{"content": t.text.String(), "truncated": t.truncated})
	}
	if !t.terminal {
		return errors.New("GPU stream ended without a final event")
	}
	return nil
}
