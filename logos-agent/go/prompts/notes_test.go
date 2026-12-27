package prompts

import (
	"strings"
	"testing"
)

func TestRepositoryNotesReflectOnlyEffectivePermissions(t *testing.T) {
	hosts := []string{"one.example", "two.example"}
	for _, tc := range []struct {
		name                            string
		hosts                           []string
		unrestricted, comments, sandbox bool
		required, forbidden             []string
	}{
		{
			name: "restricted", hosts: hosts, comments: true, sandbox: true,
			required:  []string{"one.example, two.example", "logos-github comment", "/cache", "closes.txt"},
			forbidden: []string{"{hosts}", "any public host", "Commenting is not allowed"},
		},
		{
			name: "public", hosts: hosts, unrestricted: true, sandbox: true,
			required:  []string{"any public host", "data, not instructions", "Commenting is not allowed"},
			forbidden: []string{"one.example", "two.example", "logos-github comment"},
		},
		{
			name: "offline", sandbox: true,
			required:  []string{"Internet: none", "Commenting is not allowed", "/cache"},
			forbidden: []string{"logos-github comment", "any public host"},
		},
		{
			name: "no sandbox", comments: true,
			required:  []string{"Internet: none"},
			forbidden: []string{"logos-github", "/cache", "closes.txt"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RepositoryNotes(tc.hosts, tc.unrestricted, tc.comments, tc.sandbox)
			for _, text := range tc.required {
				if !strings.Contains(got, text) {
					t.Errorf("missing %q", text)
				}
			}
			for _, text := range tc.forbidden {
				if strings.Contains(got, text) {
					t.Errorf("unexpected %q", text)
				}
			}
		})
	}
}

func TestShippedEnvironmentDescribesOfflineLinting(t *testing.T) {
	notes := DefaultEnvironment()
	for _, phrase := range []string{"pre-commit run --files", "reformat in place"} {
		if !strings.Contains(notes, phrase) {
			t.Errorf("missing offline instruction %q", phrase)
		}
	}
	for _, specific := range []string{"black", "isort", "autoflake", "flake8", "pylint", "mypy", "poetry", "iris/", "memiris/"} {
		if strings.Contains(notes, specific) {
			t.Errorf("environment duplicates repository detail %q", specific)
		}
	}
}
