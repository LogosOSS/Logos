package main

import (
	"net/url"
	"testing"
)

func TestModelInfoUsesPublicCatalogIDsAndKnownCapabilities(t *testing.T) {
	items := []catalogEntry{
		{deployment: deployment{model: 1, name: "multi", aliases: []string{"fast", "FAST", "text"}},
			vision: new(true), functionCalling: new(false), minimum: 4096},
		{deployment: deployment{model: 2, name: "text"}},
	}
	all := []deployment{items[0].deployment, items[1].deployment}
	data := catalogList(items, all, catalogEntry.modelInfo)["data"].([]document)
	if len(data) != 3 || data[0]["model_name"] != "multi" || data[1]["model_name"] != "fast" || data[2]["model_name"] != "text" {
		t.Fatalf("unexpected public IDs: %v", data)
	}
	for _, item := range data[:2] {
		info := obj(item["model_info"])
		if info["supports_vision"] != true || info["supports_function_calling"] != false || info["max_input_tokens"] != 4096 {
			t.Fatalf("incorrect capability metadata: %v", item)
		}
	}
	if info := obj(data[2]["model_info"]); info == nil || len(info) != 0 {
		t.Fatalf("unknown capabilities: %v", data[2])
	}
}

// The recommended default model carries logos_default on its own id in both
// listings, and on no other entry: not on other models, not on its aliases.
func TestCatalogMarksTheRecommendedDefault(t *testing.T) {
	items := []catalogEntry{
		{deployment: deployment{model: 1, name: "embedder"}, local: true},
		{deployment: deployment{model: 2, name: "coder", aliases: []string{"best-coder"}}, local: true, recommended: true},
	}
	if _, ok := items[0].openAI("embedder")["logos_default"]; ok {
		t.Fatal("a model without the flag is marked")
	}
	if items[1].openAI("coder")["logos_default"] != true {
		t.Fatalf("the recommended model is not marked: %v", items[1].openAI("coder"))
	}
	if _, ok := items[1].openAI("best-coder")["logos_default"]; ok {
		t.Fatal("an alias entry is marked")
	}
	all := []deployment{items[0].deployment, items[1].deployment}
	data := anthropicCatalog(items, all, url.Values{})["data"].([]map[string]any)
	marked := map[any]bool{}
	for _, entry := range data {
		if entry["logos_default"] == true {
			marked[entry["id"]] = true
		}
	}
	if len(marked) != 1 || !marked["claude-coder"] && !marked["coder"] {
		t.Fatalf("anthropic listing marks %v", marked)
	}
}

func TestAnthropicCatalogIgnoresMalformedLimit(t *testing.T) {
	all := []deployment{{model: 1, name: "first"}, {model: 2, name: "last"}}
	items := []catalogEntry{{deployment: all[0]}, {deployment: all[1]}}
	for _, limit := range []string{" 1 ", "1.5", "bad"} {
		page := anthropicCatalog(items, all, url.Values{"limit": {limit}})
		if len(page["data"].([]map[string]any)) != 2 || page["has_more"] != false {
			t.Errorf("limit %q truncated the model list: %v", limit, page)
		}
	}
}
