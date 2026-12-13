package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestSearchProviderResultsAreBoundedAndFiltered(t *testing.T) {
	page := `<html><div><a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fdocs.example%2Fg">The <b>guide</b></a><a class="result__snippet">Some &amp; more</a></div><div><a class="result__a" href="https://skip.example">Outside</a></div></html>`
	hits, err := parseSearchResults([]byte(page))
	if err != nil || len(hits) != 2 || hits[0].Title != "The guide" || hits[0].Snippet != "Some & more" {
		t.Fatal(hits, err)
	}
	result, model := searchResult(t.Context(), document{"allowed_domains": []any{"docs.example"}}, document{"query": "guide"}, func(_ context.Context, q string) ([]searchHit, error) {
		if q != "site:docs.example guide" {
			t.Fatal(q)
		}
		return hits, nil
	})
	if len(arr(result)) != 1 || !strings.Contains(model, "docs.example") || strings.Contains(model, "skip.example") {
		t.Fatal(result, model)
	}
}
func TestMessagesSearchUsesBoundedModelTurnsAndAddsUsage(t *testing.T) {
	original := document{"model": "m", "tools": []any{document{"type": "web_search_20250305", "name": "search", "max_uses": json.Number("1")}}, "messages": []any{document{"role": "user", "content": "where?"}}, "tool_choice": document{"type": "tool", "name": "search"}}
	n := 0
	turn := func(m document) (int, document) {
		n++
		if m["stream"] != false {
			t.Fatal("stream passed on subrequest")
		}
		content := []any{textPart("answer")}
		reason := "end_turn"
		if n == 1 {
			if obj(arr(m["tools"])[0])["input_schema"] == nil {
				t.Fatalf("server tool not presented to model: %v", m)
			}
			content = []any{document{"type": "tool_use", "name": "search", "id": "toolu_abc", "input": document{"query": "guide"}}}
			reason = "tool_use"
		} else if len(arr(m["messages"])) != 3 || obj(m["tool_choice"])["type"] != "auto" {
			t.Fatal(m)
		}
		return 200, document{"type": "message", "id": "msg_unit", "content": content, "stop_reason": reason, "usage": document{"input_tokens": 2, "output_tokens": 1, "cost": json.Number("0.1")}}
	}
	code, m := searchTurns(t.Context(), original, obj(arr(original["tools"])[0]), turn, func(context.Context, string) ([]searchHit, error) {
		return []searchHit{{Title: "guide", URL: "https://docs.example/", Snippet: "sample"}}, nil
	})
	if code != 200 || n != 2 || len(arr(m["content"])) != 3 || number(obj(m["usage"])["output_tokens"]) != 2 || obj(m["usage"])["cost"] != 0.2 {
		t.Fatal(m)
	}
	history := historyForSearch([]any{document{"role": "assistant", "content": m["content"]}})
	if len(history) != 3 || obj(history[1])["role"] != "user" {
		t.Fatal(history)
	}
}
