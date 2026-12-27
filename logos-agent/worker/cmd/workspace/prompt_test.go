package main

import (
	"os"
	"strings"
	"testing"
)

func TestPromptDistinguishesMissingAndEmptyNotes(t *testing.T) {
	const key = "LOGOS_SESSION_ENVIRONMENT_NOTES"
	t.Setenv("LOGOS_SESSION_IMAGES", "")
	t.Setenv(key, "   ")
	if got := prompt("task"); got != "task\n" {
		t.Errorf("blank notes restored defaults: %q", got)
	}
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	if got := prompt("task"); !strings.Contains(got, "Environment notes") || !strings.Contains(got, "pre-commit run --files") {
		t.Error("missing fallback instructions")
	}
	const image = "/artifacts/attachments/01.png"
	t.Setenv("LOGOS_SESSION_IMAGES", image)
	for _, notes := range []string{"", "custom rules"} {
		t.Setenv(key, notes)
		if got := prompt("task"); !strings.Contains(got, image) || !strings.Contains(got, notes) {
			t.Errorf("missing attachment or notes: %q", got)
		}
	}
}
