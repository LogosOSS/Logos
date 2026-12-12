package inference

import (
	"regexp"
	"slices"
	"strings"
)

// A delimiter introduces a recognized key and '='. Underscores within
// privacy tier names belong to the value.
var policyField = regexp.MustCompile(`(?:^|_)(default|privacy|latency|accuracy|quality|cost)=`)

func (p *policy) applyVirtual(name string, stored bool) *fault {
	invalid := &fault{400, "Invalid virtual model policy"}
	parts := strings.Split(strings.TrimSpace(name), "__")
	useDefault, privacy, override := "true", "", false
	for _, part := range parts[1:] {
		body, ok := strings.CutPrefix(part, "policy_")
		if !ok {
			if k, _, found := strings.Cut(part, "="); !found || k == "" {
				return invalid
			}
			continue
		}
		fields := policyField.FindAllStringSubmatchIndex(body, -1)
		if len(fields) == 0 || fields[0][0] != 0 {
			return invalid
		}
		for i, field := range fields {
			end := len(body)
			if i+1 < len(fields) {
				end = fields[i+1][0]
			}
			value := body[field[1]:end]
			if value == "" || strings.Contains(value, "=") {
				return invalid
			}
			switch body[field[2]:field[3]] {
			case "default":
				useDefault = value
			case "privacy":
				if !slices.Contains(privacyLevels, value) {
					return invalid
				}
				privacy, override = value, true
			default:
				override = true
			}
		}
	}
	switch useDefault {
	case "true":
		return nil
	case "false":
		if !override {
			return invalid
		}
	default:
		return invalid
	}
	if privacy != "" && (!stored || slices.Index(privacyLevels, privacy) < slices.Index(privacyLevels, p.privacy)) {
		p.privacy = privacy
	}
	return nil
}
