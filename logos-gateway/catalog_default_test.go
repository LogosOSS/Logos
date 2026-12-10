package main

import (
	"net/url"
	"testing"
)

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
