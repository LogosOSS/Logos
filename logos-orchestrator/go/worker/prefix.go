package worker

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const prefixBlockChars = 1024
const prefixBlocks = 32
const prefixCapacity = 20000
const prefixTTL = 15 * time.Minute

type prefixContextKey struct{}
type prefixBlock struct {
	model int64
	hash  [16]byte
}
type prefixEntry struct {
	key      prefixBlock
	provider int64
	expiry   time.Time
}
type prefixCache struct {
	disabled bool
	entries  map[prefixBlock]*list.Element
	recent   list.List
}

func prefixDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_PREFIX_AFFINITY_ENABLED"))) {
	case "", "1", "on", "true", "yes":
		return false
	default:
		return true
	}
}

// WithPrefix derives bounded hashes before admission. Only the hashes remain
// on a queued request, scoped to the caller's key and selected model.
func (r *Registry) WithPrefix(ctx context.Context, apiKey int, model int64, payload map[string]any) context.Context {
	if r.prefix.disabled || apiKey <= 0 {
		return ctx
	}
	keys := prefixKeys(apiKey, model, payload)
	if len(keys) == 0 {
		return ctx
	}
	return context.WithValue(ctx, prefixContextKey{}, keys)
}

func prefixKeys(apiKey int, model int64, payload map[string]any) []prefixBlock {
	var text strings.Builder
	remaining := prefixBlockChars * prefixBlocks
	add := func(s string) {
		if remaining <= 0 {
			return
		}
		if len(s) <= remaining {
			text.WriteString(s)
			remaining -= utf8.RuneCountInString(s)
			return
		}
		for _, ch := range s {
			text.WriteRune(ch)
			remaining--
			if remaining == 0 {
				return
			}
		}
	}
	appendRecord := func(tag string, v any) {
		add(tag)
		add("\x1f")
		if s, ok := v.(string); ok {
			add(s)
		} else if remaining > 0 {
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			if enc.Encode(v) == nil {
				add(strings.TrimSuffix(b.String(), "\n"))
			}
		}
		add("\x1e")
	}
	for _, field := range []string{"instructions", "system", "tools"} {
		v := payload[field]
		switch value := v.(type) {
		case nil:
			continue
		case string:
			if value == "" {
				continue
			}
		case []any:
			if len(value) == 0 {
				continue
			}
		case map[string]any:
			if len(value) == 0 {
				continue
			}
		}
		appendRecord(field, v)
	}
	messages, ok := payload["messages"].([]any)
	if !ok {
		messages, ok = payload["input"].([]any)
	}
	if ok {
		for _, message := range messages {
			if remaining <= 0 {
				break
			}
			appendRecord("msg", message)
		}
	} else {
		for _, field := range []string{"input", "prompt"} {
			if s, ok := payload[field].(string); ok && s != "" {
				appendRecord(field, s)
			}
		}
	}
	length := prefixBlockChars*prefixBlocks - remaining
	if length < prefixBlockChars {
		return nil
	}
	keys := make([]prefixBlock, 0, length/prefixBlockChars)
	h := sha256.New()
	h.Write([]byte(strconv.Itoa(apiKey) + "\x00"))
	chars := 0
	start := 0
	s := text.String()
	for end, ch := range s {
		chars++
		if chars == prefixBlockChars {
			end += utf8.RuneLen(ch)
			h.Write([]byte(s[start:end]))
			key := prefixBlock{model: model}
			copy(key.hash[:], h.Sum(nil))
			keys = append(keys, key)
			start = end
			chars = 0
		}
	}
	slices.Reverse(keys)
	return keys
}

func (c *prefixCache) lookup(keys []prefixBlock, now time.Time) int64 {
	for _, key := range keys {
		if elem := c.entries[key]; elem != nil {
			e := elem.Value.(prefixEntry)
			if !now.Before(e.expiry) {
				delete(c.entries, key)
				c.recent.Remove(elem)
				continue
			}
			c.recent.MoveToBack(elem)
			return e.provider
		}
	}
	return 0
}
func (c *prefixCache) record(keys []prefixBlock, provider int64, now time.Time) {
	if len(keys) == 0 {
		return
	}
	if c.entries == nil {
		c.entries = make(map[prefixBlock]*list.Element)
	}
	expiry := now.Add(prefixTTL)
	for _, key := range keys {
		entry := prefixEntry{key, provider, expiry}
		if elem := c.entries[key]; elem != nil {
			elem.Value = entry
			c.recent.MoveToBack(elem)
		} else {
			c.entries[key] = c.recent.PushBack(entry)
		}
	}
	for len(c.entries) > prefixCapacity {
		oldest := c.recent.Front()
		delete(c.entries, oldest.Value.(prefixEntry).key)
		c.recent.Remove(oldest)
	}
}

// PrefixProviders looks up model-specific affinity for automatic routing.
// Hash the common prompt once outside the registry lock.
func (r *Registry) PrefixProviders(apiKey int, payload map[string]any, models []int64) map[int64]int64 {
	if apiKey <= 0 || r.prefix.disabled {
		return nil
	}
	keys := prefixKeys(apiKey, 0, payload)
	if len(keys) == 0 {
		return nil
	}
	out := make(map[int64]int64)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, model := range models {
		for i := range keys {
			keys[i].model = model
		}
		if provider := r.prefix.lookup(keys, now); provider != 0 {
			out[model] = provider
		}
	}
	return out
}
