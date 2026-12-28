package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrokerEnvelopeAndReply(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	t.Setenv("LOGOS_STATE_DIR", dir)
	done := make(chan int, 1)
	go func() {
		done <- githubRequest([]string{"--timeout", "4", "issues", "--label", "a", "--label", "b", "--assignee", "bot", "--state", "all", "--page", "2"})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		paths, _ := filepath.Glob(filepath.Join(dir, "github-requests", "*.json"))
		if len(paths) == 1 && !strings.HasPrefix(filepath.Base(paths[0]), ".") {
			raw, err := os.ReadFile(paths[0])
			var req document
			if err != nil || json.Unmarshal(raw, &req) != nil || req["action"] != "issues" || req["page"] != 2.0 || req["state"] != "all" || req["assignee"] != "bot" || fmt.Sprint(req["labels"]) != "[a b]" {
				t.Fatalf("request %s: %v", raw, err)
			}
			if err = atomicJSON(filepath.Join(dir, "github"), filepath.Base(paths[0]), map[string]any{"ok": true, "issues": []any{}}, false); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request did not appear")
		}
		time.Sleep(time.Millisecond)
	}
	if result := <-done; result != 0 {
		t.Fatal(result)
	}
	if got := githubRequest([]string{"--timeout", "0", "issue", "7"}); got != 2 {
		t.Fatal(got)
	}
}

func TestBrokerRejectsAmbiguousRequests(t *testing.T) {
	for _, args := range [][]string{nil, {"unknown"}, {"issue"}, {"issue", "text"}, {"comment", "7", ""}, {"issues", "--state", "hidden"}, {"issues", "extra"}, {"--timeout", "later"}} {
		if _, _, err := requestArgs(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	req, timeout, err := requestArgs([]string{"comment", "7", "offline fixture"})
	if err != nil || timeout != 180*time.Second || req["body"] != "offline fixture" || req["number"] != 7 {
		t.Fatal(req, timeout, err)
	}
}

func TestRootProgressIsIndependentOfChildMessages(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_STATE_DIR", dir)
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "active-origin"), []byte(fmt.Sprint(time.Now().Unix()-650)), 0600); err != nil {
		t.Fatal(err)
	}
	a := newActivity()
	start := map[string]any{"type": "system", "session_id": "root", "subtype": "task_started", "task_type": "local_agent", "tool_use_id": "call", "task_id": "child-id"}
	a.observe(start, "root")
	parent := map[string]any{"type": "assistant", "parent_tool_use_id": nil, "session_id": "root", "uuid": "first", "message": map[string]any{
		"id": "a", "role": "assistant", "content": []any{map[string]any{"type": "tool_use", "name": "Task", "id": "call"}, map[string]any{"type": "text", "text": "Logos progress: 35%"}}}}
	a.observe(parent, "root")
	a.observe(start, "root")
	child := map[string]any{"type": "assistant", "parent_tool_use_id": "call", "session_id": "root", "uuid": "second", "message": map[string]any{
		"id": "b", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Logos progress: 99%"}}}}
	a.observe(child, "root")
	child["isReplay"] = true
	a.observe(child, "root")
	if a.data["subagent_count"] != 1 || a.data["progress_percent"] != 35 || a.data["progress_active_s"].(int64) < 650 || len(a.rows) != 2 || !strings.HasPrefix(a.rows[1].Actor, "child-") {
		t.Fatal(a.data, a.rows)
	}
	a.message("root", "main", "c", "third", strings.Repeat("ü", 16385))
	if !a.rows[2].Truncated || len([]rune(a.rows[2].Text)) != 16384 {
		t.Fatal("message was not bounded by rune count")
	}
	for i := range 5 {
		a.message("root", "main", fmt.Sprint(i), fmt.Sprint(i), strings.Repeat("x", 16384))
	}
	if len(a.rows) != 4 || a.omitted != 4 {
		t.Fatal(len(a.rows), a.omitted)
	}
}

func TestToolSummariesAndUsageReceipts(t *testing.T) {
	for _, tc := range []struct {
		name string
		args document
		want string
	}{
		{"Read", map[string]any{"file_path": checkout + "/test.go", "offset": 12.0}, "test.go:12"},
		{"Bash", map[string]any{"command": "go test\n ./..."}, "go test ./..."},
		{"Grep", map[string]any{"path": checkout + "/lib", "pattern": "value"}, "value in lib"},
		{"Glob", map[string]any{"pattern": "*.go"}, "*.go"},
		{"Edit", map[string]any{"file_path": checkout + "/note"}, "note"},
		{"Task", map[string]any{"description": "check"}, "check"},
		{"WebSearch", map[string]any{"query": "terms"}, "terms"},
		{"TodoWrite", map[string]any{"todos": []any{map[string]any{"content": "read", "status": "in_progress"}}}, "1 steps, on 'read'"},
		{"Other", map[string]any{"b": "second", "a": "first"}, "first"},
	} {
		if got := toolDetail(tc.name, tc.args); got != tc.want {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
	u := usage{}
	msg := map[string]any{"content": []any{map[string]any{"type": "text", "text": "Request timed out. If the API is slow to answer, set API_TIMEOUT_MS"}, map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "note"}}}, "usage": map[string]any{"input_tokens": 3.0, "cache_creation_input_tokens": 2.0, "output_tokens": 4.0}}
	if !render(map[string]any{"type": "assistant", "message": msg}, &u) || u.in != 5 || u.out != 4 {
		t.Fatal(u)
	}
	if render(map[string]any{"type": "assistant", "parent_tool_use_id": "child", "message": msg}, &u) {
		t.Fatal("child timeout triggered a root retry")
	}
	render(map[string]any{"type": "result", "subtype": "success", "usage": map[string]any{"input_tokens": 12.0, "output_tokens": 4.0}}, &u)
	if u.in != 12 || u.out != 8 {
		t.Fatal(u)
	}
}
