// Package effort maps reasoning levels onto scales reported by inference providers.
package effort

import (
	"regexp"
	"slices"
	"strings"
)

var effortLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
var supportedEfforts = regexp.MustCompile(`(?i)(?:supported\s+(?:values|types|levels)\s*(?:are)?|expected\s+one\s+of)\s*:?\s*([^\n"]+)`)
var effortWord = regexp.MustCompile(`[a-z]+`)

// Scale is immutable after publication. An empty scale keeps the payload intact.
type Scale map[string]bool

// Rejection accepts only effort diagnostics listing known levels.
func Rejection(body []byte) Scale {
	text := strings.ToLower(string(body))
	if !strings.Contains(text, "effort") {
		return nil
	}
	match := supportedEfforts.FindStringSubmatch(text)
	if match == nil {
		return nil
	}
	accepted := Scale{}
	for _, word := range effortWord.FindAllString(match[1], -1) {
		if slices.Contains(effortLevels, word) {
			accepted[word] = true
		}
	}
	return accepted
}

// Level prefers the next higher supported level. If none fits, use the highest
// available level. Unknown levels follow the mapping for high.
func (s Scale) Level(value string) string {
	if len(s) == 0 || value == "none" || s[value] {
		return value
	}
	rank := slices.Index(effortLevels, value)
	if rank < 0 {
		rank = slices.Index(effortLevels, "high")
	}
	for _, level := range effortLevels[rank:] {
		if s[level] {
			return level
		}
	}
	for k := rank - 1; k >= 0; k-- {
		if s[effortLevels[k]] {
			return effortLevels[k]
		}
	}
	return value
}

// Apply rewrites a request-owned payload. Template kwargs override the protocol fields. Apply the learned scale to
// every populated field but record only the effective effort.
func (s Scale) Apply(payload map[string]any) (string, bool) {
	effective, changed := "", false
	for _, path := range [][2]string{{"chat_template_kwargs", "reasoning_effort"}, {"", "reasoning_effort"}, {"reasoning", "effort"}, {"output_config", "effort"}} {
		fields := payload
		if path[0] != "" {
			fields, _ = payload[path[0]].(map[string]any)
		}
		raw, ok := fields[path[1]].(string)
		if !ok {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(raw))
		if len(s) > 0 {
			value = s.Level(value)
			if value != raw {
				fields[path[1]] = value
				changed = true
			}
		}
		if effective == "" {
			effective = value
		}
	}
	return effective, changed
}
