package main

import (
	"strings"
	"testing"
)

func TestNormalizeWorkflowTag(t *testing.T) {
	for in, want := range map[string]string{
		"Summarise Ticket":      "summarise-ticket",
		"  a__b  c ":            "a-b-c",
		"Ünï/code!":             "ncode",
		"--x--":                 "x",
		"!!!":                   "",
		strings.Repeat("a", 90): strings.Repeat("a", 80),
	} {
		if got := normalizeWorkflowTag(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestUniqueWorkflowTagAndStepName(t *testing.T) {
	taken := map[string]bool{"chat": true, "chat-2": true}
	if got := uniqueWorkflowTag("chat", taken); got != "chat-3" || !taken["chat-3"] {
		t.Fatal(got)
	}
	long := strings.Repeat("a", 80)
	taken = map[string]bool{long: true}
	if got := uniqueWorkflowTag(long, taken); len(got) != 80 || !strings.HasSuffix(got, "-2") {
		t.Fatal(got)
	}
	used := map[string]bool{}
	for _, want := range []string{"Step", "Step (2)", "Step (3)"} {
		if got := uniqueStepName("Step", used); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestStepNameAndNodeID(t *testing.T) {
	if got := stepName("  Summarise  "); got != "Summarise" {
		t.Fatal(got)
	}
	if got := stepName(strings.Repeat("x", 300)); len([]rune(got)) != maxStepNameLength {
		t.Fatal(len(got))
	}
	if stepName(nil) != "" || stepName(5) != "" {
		t.Fatal("non-text names are ignored")
	}
	if mermaidNodeID("B_1") != "B_1" || mermaidNodeID("a b") != "" || mermaidNodeID("a-b") != "" {
		t.Fatal("node id")
	}
	if mermaidNode(analysisRow{"node": "bad id", "node_id": "N2"}) != "N2" {
		t.Fatal("node_id fallback")
	}
}

func TestSeedSLOOnlyFromDecidedReviews(t *testing.T) {
	if seedSLO(reviewDecision{status: "pending", slo: "ux-critical"}) != nil {
		t.Fatal("pending hands none")
	}
	if got := seedSLO(reviewDecision{status: "overridden", slo: "ux-critical"}); got == nil || *got != "ux-critical" {
		t.Fatal(got)
	}
}
