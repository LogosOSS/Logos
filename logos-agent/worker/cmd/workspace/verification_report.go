package main

import (
	"os"
	"regexp"
	"strings"
)

const (
	reportBegin = "<!-- logos-agent:report -->"
	reportEnd   = "<!-- /logos-agent:report -->"
)

var managedReport = regexp.MustCompile("(?ms)^" + reportBegin + "\\r?\\n.*?^" + reportEnd + "\\r?$")

// Older workspace images emitted this exact block without report markers.
var legacyReport = regexp.MustCompile("(?m)^(?:closes #\\d+\\n)*\\n?## Verification\\n\\n" +
	"(?:Offline compile/type checks|Build and test command): \\*\\*(?:passed|failed)\\*\\*\\." +
	"(?:\\n\\n```text\\n(?:[^`]|`[^`]|``[^`])*?\\n```)?" +
	"(?:\\n\\nDraft: fix the reported failure or unavailable dependencies before requesting review\\.)?" +
	"\\n\\n<sub>🤖 Written by [^\\n<]+ · Logos agent session \\d+</sub>$")

func verificationBody() string {
	var lines []string
	for _, p := range strings.Split(os.Getenv("LOGOS_SESSION_CLOSES"), ",") {
		n := strings.TrimLeft(strings.TrimSpace(p), "#")
		if digits.MatchString(n) {
			lines = append(lines, "closes #"+n)
		}
	}
	var sections []string
	if len(lines) > 0 {
		sections = append(sections, strings.Join(lines, "\n"))
	}
	v := os.Getenv("LOGOS_SESSION_VERIFICATION")
	if v != "" {
		output := os.Getenv("LOGOS_SESSION_VERIFICATION_OUTPUT")
		status := "Offline compile/type checks: **" + v + "**."
		if os.Getenv("LOGOS_VERIFICATION_MODE") == "repository" {
			status = "Build and test command: **" + v + "**."
		} else if v == "passed" && strings.HasSuffix(output, "[verify] No changed Java or Angular service; no compile check selected.") {
			status = "No changed Java or Angular service required an offline compile check."
		}
		sections = append(sections, "## Verification\n\n"+status)
		if v != "passed" {
			// Indent diagnostics so untrusted output cannot close the report block.
			if output != "" {
				output = strings.ReplaceAll(output, "\r\n", "\n")
				output = strings.ReplaceAll(output, "\r", "\n")
				tail := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
				sections = append(sections, "    "+strings.Join(tail[max(0, len(tail)-12):], "\n    "))
			}
			sections = append(sections, "Draft: fix the reported failure or unavailable dependencies before requesting review.")
		}
	}
	if d := strings.TrimSpace(os.Getenv("LOGOS_SESSION_DISCLOSURE")); d != "" {
		sections = append(sections, d)
	}
	body := strings.Join(sections, "\n\n")
	if v != "" {
		body = reportBegin + "\n" + body + "\n" + reportEnd
	}
	return body
}

func updateBody(existing string) string {
	body := verificationBody()
	for _, pattern := range []*regexp.Regexp{managedReport, legacyReport} {
		if at := pattern.FindStringIndex(existing); at != nil {
			end := at[1]
			if existing[end-1] == '\r' {
				end--
			}
			return existing[:at[0]] + body + existing[end:]
		}
	}
	if body == "" {
		return existing
	}
	if existing == "" {
		return body
	}
	return existing + "\n\n" + body
}
