package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArtifactReplacementAndBoundedRegularReads(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "result.json")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegular(path, 64); err == nil {
		t.Fatal("followed symlink")
	}
	if _, err := readRegular(target, 4); err == nil {
		t.Fatal("read oversized artifact")
	}
	if err := atomicJSON(dir, "result.json", document{"value": "new"}, true); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(target)
	if string(b) != "original" {
		t.Fatal("modified link target")
	}
	var result document
	b, err := readRegular(path, 64)
	if err != nil || json.Unmarshal(b, &result) != nil || result["value"] != "new" {
		t.Fatal("invalid replacement")
	}
}
func TestTranscriptsAreDataOnly(t *testing.T) {
	src, dest, outside := t.TempDir(), t.TempDir(), t.TempDir()
	for name, body := range map[string]string{"discuss.jsonl": "visible", "settings.json": "configuration"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(src, "settings.json"), filepath.Join(src, "linked.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "capture"), filepath.Join(dest, "discuss.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := transferTranscripts(src, dest); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dest)
	if len(entries) != 1 || entries[0].Name() != "discuss.jsonl" || entries[0].Type()&os.ModeSymlink != 0 {
		t.Fatal(entries)
	}
	if _, err := os.Stat(filepath.Join(outside, "capture")); !os.IsNotExist(err) {
		t.Fatal("followed destination link")
	}
}
func TestRootActivityAndRedaction(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	t.Setenv("GITHUB_TOKEN", "test-credential")
	observe := newActivity()
	const greeting = "hello"
	for i := 0; i < 2; i++ {
		msg := map[string]any{"role": "assistant", "model": "offline", "id": "μ", "content": []any{map[string]any{"type": "text", "text": greeting + " test-credential"}}}
		observe.observe(document{"type": "assistant", "message": msg, "session_id": "root", "parent_tool_use_id": nil, "uuid": "one"}, "root")
	}
	b, err := os.ReadFile(filepath.Join(dir, "messages.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(observe.rows) != 1 || observe.rows[0].Text != "hello ***" || strings.Contains(string(b), "credential") {
		t.Fatal(string(b))
	}
	if jsonWord("🧪μ&") != `"\ud83e\uddea\u03bc&"` {
		t.Fatal(jsonWord("🧪μ&"))
	}
	for _, s := range []string{"Authorization: Bearer abcdefghijklmnop", "https://fixture:password@host/", "github_pat_0123456789abcdefgh"} {
		if redact(s) == s {
			t.Fatalf("left input intact: %s", s)
		}
	}
}
func TestContinuedUsageAndChangeProof(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	if err := atomicJSON(dir, "result.json", document{"tokens_in": 7, "tokens_out": 3, "cost_usd": 0.1, "candidate_tree": "agent-supplied", "committed": true}, false); err != nil {
		t.Fatal(err)
	}
	r := document{}
	restoreUsage(r)
	if len(r) != 3 || number(r["tokens_in"]) != 7 {
		t.Fatal(r)
	}
	if !cmdTimeout("Request timed out. If the API is slow to answer, set API_TIMEOUT_MS") || cmdTimeout("tool did not finish in time") {
		t.Fatal("CLI timeout detection")
	}
}
func TestSessionSubjectAndExplicitEnvironmentNotes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	t.Setenv("LOGOS_SESSION_SUBJECT", "fallback")
	if err := os.WriteFile(filepath.Join(dir, "commit.txt"), []byte("\nlogos:  tidy up fixtures.\nignored"), 0600); err != nil {
		t.Fatal(err)
	}
	if subject() != "Tidy up fixtures" {
		t.Fatal(subject())
	}
	t.Setenv("LOGOS_SESSION_ENVIRONMENT_NOTES", "")
	t.Setenv("LOGOS_SESSION_IMAGES", "")
	if prompt("task") != "task\n" {
		t.Fatal(prompt("task"))
	}
	t.Setenv("LOGOS_SESSION_ENVIRONMENT_NOTES", "custom rules")
	if prompt("task") != "task\n\ncustom rules\n" {
		t.Fatal(prompt("task"))
	}
	t.Setenv("LOGOS_SESSION_CLOSES", "14,#30,other")
	t.Setenv("LOGOS_SESSION_VERIFICATION", "failed")
	t.Setenv("LOGOS_SESSION_VERIFICATION_OUTPUT", "found issue")
	body := verificationBody()
	for _, expected := range []string{"closes #14\ncloses #30", "**failed**", "Draft:", "found issue"} {
		if !strings.Contains(body, expected) {
			t.Fatal(body)
		}
	}
}

func TestReminderUsesOnlyItsPrivateRegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "record")
	if err := os.WriteFile(path, []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	if !reminderDue(path, 610) || reminderDue(path, 620) || !reminderDue(path, 1210) {
		t.Fatal("reminder interval")
	}
	other := filepath.Join(dir, "other")
	if err := os.Symlink(path, other); err != nil {
		t.Fatal(err)
	}
	if reminderDue(other, 2000) {
		t.Fatal("accepted a symbolic link")
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, other); err != nil {
		t.Fatal(err)
	}
	if reminderDue(other, 2000) {
		t.Fatal("accepted a multiply linked file")
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if reminderDue(path, 2000) || reminderDue(dir, 2000) || reminderDue("", 2000) {
		t.Fatal("accepted nonprivate or invalid file")
	}
	if v, err := os.ReadFile(path); err != nil || string(v) != "1210" {
		t.Fatal(string(v), err)
	}
}
