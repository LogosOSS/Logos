package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

type modelDirectory struct {
	visible, hidden []Model
	windows         map[string]worker.ContextWindow
}

func (d modelDirectory) Models(_ context.Context, key int) ([]Model, error) {
	if key != 3 {
		return nil, sql.ErrNoRows
	}
	return d.visible, nil
}

func (d modelDirectory) Names(context.Context) ([]Model, error) {
	return slices.Concat(d.visible, d.hidden), nil
}

func (d modelDirectory) get(t *testing.T, path, key, role string, anthropic bool, status int) map[string]any {
	t.Helper()
	c := Catalog{
		Auth:  &identity.Public{Store: directory{role}},
		Store: d,
		Start: time.Unix(100, 0).UTC(),
		Stats: func(context.Context) map[string]worker.ContextWindow { return d.windows },
	}
	mux := http.NewServeMux()
	c.Routes(mux)
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if anthropic {
		r.Header.Set("Anthropic-Version", "2023-06-01")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s returned %d, want %d: %s", path, w.Code, status, w.Body)
	}
	var body map[string]any
	decoder := json.NewDecoder(w.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func checkModelResponse(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("model response = %#v, want %#v", got, want)
	}
}

func openAIEntry(name string) map[string]any {
	return map[string]any{"id": name, "object": "model", "created": json.Number("100"), "owned_by": "logos"}
}

func TestModelDirectory(t *testing.T) {
	d := modelDirectory{
		visible: []Model{{Name: "text"}, {Name: "org/mini-v1"}},
		hidden:  []Model{{Name: "private"}},
	}
	empty := modelDirectory{}
	t.Run("list", func(t *testing.T) {
		body := d.get(t, "/v1/models", "client", "", false, 200)
		checkModelResponse(t, body, map[string]any{
			"object": "list", "data": []any{openAIEntry("text"), openAIEntry("org/mini-v1")},
		})
	})
	t.Run("empty", func(t *testing.T) {
		body := empty.get(t, "/v1/models", "client", "", false, 200)
		checkModelResponse(t, body, map[string]any{"object": "list", "data": []any{}})
	})
	for _, tc := range []struct{ name, path, canonical string }{
		{"retrieve", "/v1/models/text", "text"},
		{"slash", "/v1/models/org/mini-v1", "org/mini-v1"},
		{"planner", "/v1/models/org_mini-v1", "org/mini-v1"},
		{"replica", "/openai/models/planner-org_mini-v1-2", "org/mini-v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkModelResponse(t, d.get(t, tc.path, "client", "", false, 200), openAIEntry(tc.canonical))
		})
	}
	t.Run("not_found", func(t *testing.T) {
		empty.get(t, "/v1/models/missing", "client", "", false, 404)
	})
	t.Run("no_grant", func(t *testing.T) {
		d.get(t, "/v1/models/private", "client", "", false, 404)
	})
	for _, path := range []string{"/v1/models", "/v1/models/text"} {
		t.Run("unauthorized"+path, func(t *testing.T) {
			d.get(t, path, "", "", false, 401)
			d.get(t, path, "invalid", "", false, 401)
		})
	}
}

func TestOpenAIModelWindows(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window worker.ContextWindow
		fields map[string]any
	}{
		{"active", worker.ContextWindow{Min: 40960, Max: 40960}, map[string]any{
			"max_model_len":             json.Number("40960"),
			"max_model_len_current_min": json.Number("40960"),
			"max_model_len_current_max": json.Number("40960"),
		}},
		{"mixed", worker.ContextWindow{Min: 33000, Max: 262144, Overall: 262144}, map[string]any{
			"max_model_len":             json.Number("33000"),
			"max_model_len_current_min": json.Number("33000"),
			"max_model_len_current_max": json.Number("262144"),
			"max_model_len_overall":     json.Number("262144"),
		}},
		{"upstream", worker.ContextWindow{Min: 262144, Max: 262144, Overall: 262144}, map[string]any{
			"max_model_len":             json.Number("262144"),
			"max_model_len_current_min": json.Number("262144"),
			"max_model_len_current_max": json.Number("262144"),
			"max_model_len_overall":     json.Number("262144"),
		}},
		{"offline", worker.ContextWindow{Overall: 131072}, map[string]any{"max_model_len_overall": json.Number("131072")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := modelDirectory{
				visible: []Model{{Name: "sized"}, {Name: "unknown"}},
				windows: map[string]worker.ContextWindow{"sized": tc.window, "private": {Min: 8192, Max: 8192, Overall: 8192}},
			}
			want := openAIEntry("sized")
			maps.Copy(want, tc.fields)
			body := d.get(t, "/v1/models", "client", "", false, 200)
			checkModelResponse(t, body, map[string]any{"object": "list", "data": []any{want, openAIEntry("unknown")}})
			checkModelResponse(t, d.get(t, "/v1/models/sized", "client", "", false, 200), want)
		})
	}
}

func TestAnthropicModelDetails(t *testing.T) {
	d := modelDirectory{
		visible: []Model{
			{Name: "org/small", Description: "Small model", Aliases: []string{"fast"}},
			{Name: "other"},
			{Name: "cold"},
		},
		windows: map[string]worker.ContextWindow{
			"org/small": {Min: 33000, Max: 262144, Overall: 262144},
			"cold":      {Overall: 131072},
		},
	}
	entry := func(id, display string, input any) map[string]any {
		return map[string]any{
			"type": "model", "id": id, "display_name": display, "created_at": "1970-01-01T00:01:40Z",
			"max_input_tokens": input, "max_tokens": nil, "capabilities": nil, "allowed_fallback_models": nil,
		}
	}
	body := d.get(t, "/v1/models", "client", "", true, 200)
	checkModelResponse(t, body, map[string]any{
		"first_id": "claude-org/small", "last_id": "claude-cold", "has_more": false,
		"data": []any{
			entry("claude-org/small", "Small model", json.Number("33000")),
			entry("claude-other", "other", nil),
			entry("claude-cold", "cold", json.Number("131072")),
		},
	})
}

func TestAnthropicModelNames(t *testing.T) {
	collisions := modelDirectory{
		visible: []Model{{Name: "foo"}, {Name: "claude-foo"}, {Name: "bar"}, {Name: "baz", Aliases: []string{"claude-bar"}}},
	}
	native := modelDirectory{
		visible: []Model{{Name: "org/mini"}, {Name: "claude-native"}, {Name: "my-Anthropic-proxy"}},
	}
	hidden := modelDirectory{visible: []Model{{Name: "foo"}}, hidden: []Model{{Name: "claude-foo"}}}
	for _, tc := range []struct {
		name string
		d    modelDirectory
		role string
		ids  []string
	}{
		{"native", native, "", []string{"claude-org/mini", "claude-native", "my-Anthropic-proxy"}},
		{"collisions", collisions, "", []string{"foo", "claude-foo", "bar", "claude-baz"}},
		{"platform_admin", hidden, "logos_admin", []string{"foo"}},
		{"team_admin", hidden, "app_admin", []string{"foo"}},
		{"developer", hidden, "app_developer", []string{"claude-foo"}},
		{"no_role", hidden, "", []string{"claude-foo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.d.get(t, "/v1/models", "client", tc.role, true, 200)
			checkModelPage(t, body, tc.ids, false)
			if tc.name == "native" {
				checkModelResponse(t, body["data"].([]any)[0].(map[string]any)["display_name"], "org/mini")
			}
		})
	}
}

func checkModelPage(t *testing.T, body map[string]any, ids []string, more bool) {
	t.Helper()
	if len(ids) == 0 {
		checkModelResponse(t, body, map[string]any{"first_id": nil, "last_id": nil, "has_more": false, "data": []any{}})
		return
	}
	var got []string
	for _, entry := range body["data"].([]any) {
		got = append(got, entry.(map[string]any)["id"].(string))
	}
	checkModelResponse(t, got, ids)
	checkModelResponse(t, body["first_id"], ids[0])
	checkModelResponse(t, body["last_id"], ids[len(ids)-1])
	checkModelResponse(t, body["has_more"], more)
}

func TestAnthropicModelPages(t *testing.T) {
	d := modelDirectory{visible: []Model{{Name: "a"}, {Name: "b"}, {Name: "c"}}}
	all := []string{"claude-a", "claude-b", "claude-c"}
	for _, tc := range []struct {
		name, query string
		ids         []string
		more        bool
	}{
		{"limit", "limit=2", all[:2], true},
		{"no_remainder", "limit=10", all, false},
		{"after", "after_id=claude-b", all[2:], false},
		{"end", "after_id=claude-c", nil, false},
		{"stale", "after_id=gone", all, false},
		{"whitespace", "limit=%201%20", all[:1], true},
		{"invalid", "limit=bad", all, false},
		{"minimum", "limit=0", all[:1], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := d.get(t, "/v1/models?"+tc.query, "client", "", true, 200)
			checkModelPage(t, body, tc.ids, tc.more)
		})
	}
	t.Run("empty", func(t *testing.T) {
		empty := modelDirectory{}
		checkModelPage(t, empty.get(t, "/v1/models", "client", "", true, 200), nil, false)
	})
}
