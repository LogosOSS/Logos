// Package discovery refreshes the database-backed cloud model catalog.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type provider struct {
	ID                             int64
	URL, Key, Header, Format, Kind string
}
type model struct {
	Name, Endpoint    string
	Min, Max, Overall int64
}
type catalog struct {
	Models map[string]model
	Logos  bool
}

func checkedURL(raw string, credential bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New("invalid provider URL")
	}
	if credential && u.Scheme != "https" && !(strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, errors.New("provider credentials require HTTPS")
	}
	return u, nil
}
func headers(p provider) (http.Header, error) {
	h := make(http.Header)
	h.Set("Accept", "application/json")
	if p.Kind == "anthropic" {
		h.Set("anthropic-version", "2023-06-01")
	}
	if p.Key == "" {
		return h, nil
	}
	name, format := strings.TrimSpace(p.Header), p.Format
	if name == "" {
		name = "Authorization"
		if p.Kind == "anthropic" {
			name = "x-api-key"
		}
		if format == "" && name == "Authorization" {
			format = "Bearer {}"
		}
	}
	if format == "" {
		format = "{}"
	}
	// Accept the stored Python format string's escaped braces and positional key.
	var value strings.Builder
	for i := 0; i < len(format); {
		rest := format[i:]
		switch {
		case strings.HasPrefix(rest, "{{"):
			value.WriteByte('{')
			i += 2
		case strings.HasPrefix(rest, "}}"):
			value.WriteByte('}')
			i += 2
		case strings.HasPrefix(rest, "{}"):
			value.WriteString(p.Key)
			i += 2
		case strings.HasPrefix(rest, "{0}"):
			value.WriteString(p.Key)
			i += 3
		case rest[0] == '{' || rest[0] == '}':
			return nil, errors.New("invalid provider credential format")
		default:
			value.WriteByte(rest[0])
			i++
		}
	}
	h.Set(name, value.String())
	return h, nil
}
func get(ctx context.Context, client *http.Client, u *url.URL, h http.Header) (json.RawMessage, error) {
	req, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return nil, e
	}
	req.Header = h.Clone()
	res, e := client.Do(req)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("upstream returned HTTP %d", res.StatusCode)
	}
	const limit = 32 << 20
	b, e := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if len(b) > limit {
		return nil, errors.New("model list too large")
	}
	return b, e
}
func positive(row map[string]json.RawMessage, keys ...string) int64 {
	for _, k := range keys {
		var n json.Number
		if json.Unmarshal(row[k], &n) == nil {
			if v, e := strconv.ParseInt(string(n), 10, 32); e == nil && v > 0 {
				return v
			}
		}
	}
	return 0
}
func safeName(s string) bool {
	return strings.TrimSpace(s) != "" && strings.IndexFunc(s, unicode.IsControl) < 0
}
func cloudModels(ctx context.Context, client *http.Client, p provider) (catalog, error) {
	out := catalog{Models: map[string]model{}, Logos: true}
	u, e := checkedURL(p.URL, p.Key != "")
	if e != nil {
		return out, e
	}
	if tail := path.Base(u.Path); tail != "v1" && tail != "v2" {
		u = u.JoinPath("v1")
	}
	u = u.JoinPath("models")
	h, e := headers(p)
	if e != nil {
		return out, e
	}
	cursors := map[string]bool{}
	for range 50 {
		body, e := get(ctx, client, u, h)
		if e != nil {
			return out, e
		}
		var page struct {
			Data   []json.RawMessage
			More   bool   `json:"has_more"`
			Cursor string `json:"last_id"`
		}
		if len(body) > 0 && strings.HasPrefix(strings.TrimSpace(string(body)), "[") && len(cursors) == 0 {
			e = json.Unmarshal(body, &page.Data)
		} else {
			e = json.Unmarshal(body, &page)
		}
		if e != nil || page.Data == nil {
			return out, errors.New("incomplete model list")
		}
		for _, raw := range page.Data {
			var fields struct {
				ID    string
				Owner string `json:"owned_by"`
			}
			if json.Unmarshal(raw, &fields) != nil || !safeName(fields.ID) {
				continue
			}
			var values map[string]json.RawMessage
			if e := json.Unmarshal(raw, &values); e != nil {
				return out, e
			}
			name := strings.TrimSpace(fields.ID)
			m := model{Name: name, Min: positive(values, "max_model_len_current_min", "max_model_len", "context_window", "context_length", "max_context_length", "max_input_tokens"), Max: positive(values, "max_model_len_current_max"), Overall: positive(values, "max_model_len_overall")}
			if m.Max == 0 {
				m.Max = m.Min
			}
			if m.Overall == 0 {
				m.Overall = m.Max
			}
			out.Models[name] = m
			out.Logos = out.Logos && strings.EqualFold(strings.TrimSpace(fields.Owner), "logos")
		}
		if !page.More {
			return out, nil
		}
		if page.Cursor == "" || cursors[page.Cursor] {
			return out, errors.New("invalid listing cursor")
		}
		cursors[page.Cursor] = true
		u.RawQuery = url.Values{"after_id": {page.Cursor}}.Encode()
	}
	return out, errors.New("too many model listing pages")
}

type deployment struct {
	ID, Model, Status string
	Updated           any `json:"updated_at"`
	Created           any `json:"created_at"`
}

func azureOperation(name string) (string, string) {
	lower := strings.ToLower(name)
	suffix, key, fallback := "chat/completions", "CHAT", "2025-01-01-preview"
	switch {
	case strings.Contains(lower, "embedding") || strings.HasPrefix(lower, "te-"):
		suffix, key, fallback = "embeddings", "EMBEDDINGS", "2024-02-01"
	case strings.Contains(lower, "whisper") || strings.Contains(lower, "transcribe"):
		suffix, key, fallback = "audio/transcriptions", "AUDIO", "2025-04-01-preview"
	case strings.Contains(lower, "tts"):
		suffix, key, fallback = "audio/speech", "AUDIO", "2025-04-01-preview"
	case strings.Contains(lower, "dall-e") || strings.HasPrefix(lower, "dalle") || strings.Contains(lower, "image"):
		suffix, key, fallback = "images/generations", "IMAGE", "2024-02-01"
	case strings.HasPrefix(lower, "gpt-5") && !strings.Contains(lower, "chat"):
		suffix, key, fallback = "responses", "RESPONSES", "2025-04-01-preview"
	case strings.HasPrefix(lower, "claude-"):
		return "anthropic/v1/messages", ""
	}
	return suffix, env("LOGOS_AZURE_"+key+"_API_VERSION", fallback)
}
func env(key, defaultValue string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return defaultValue
}
func azureList(ctx context.Context, client *http.Client, p provider) ([]deployment, error) {
	if p.Key == "" {
		return nil, errors.New("missing Azure key")
	}
	u, e := checkedURL(p.URL, true)
	if e != nil {
		return nil, e
	}
	u.Path = "/openai/deployments"
	u.RawPath = ""
	u.RawQuery = url.Values{"api-version": {env("LOGOS_AZURE_DEPLOYMENTS_API_VERSION", "2023-03-15-preview")}}.Encode()
	b, e := get(ctx, client, u, http.Header{"Api-Key": {p.Key}})
	if e != nil {
		return nil, e
	}
	var list struct{ Data []deployment }
	if json.Unmarshal(b, &list) != nil || list.Data == nil {
		return nil, errors.New("incomplete Azure deployment list")
	}
	return list.Data, nil
}
func normalized(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(s))
}
func azurePlan(p provider, list []deployment, batch map[string]bool) catalog {
	base, _ := url.Parse(p.URL)
	root := base.Scheme + "://" + base.Host
	byModel := map[string][]string{}
	for _, d := range list {
		if safeName(d.Model) && safeName(d.ID) && (d.Status == "" || strings.EqualFold(d.Status, "succeeded")) {
			byModel[d.Model] = append(byModel[d.Model], d.ID)
		}
	}
	out := catalog{Models: map[string]model{}}
	for name, ids := range byModel {
		slices.Sort(ids)
		interactive := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return batch[id] })
		if len(interactive) > 0 {
			ids = interactive
		}
		chosen := ids[0]
		for _, id := range ids {
			if normalized(id) == normalized(name) {
				chosen = id
				break
			}
		}
		op, v := azureOperation(name)
		endpoint := root + "/openai/deployments/" + url.PathEscape(chosen) + "/" + op
		if v != "" {
			endpoint += "?" + url.Values{"api-version": {v}}.Encode()
		}
		out.Models[name] = model{Name: name, Endpoint: endpoint}
	}
	return out
}
