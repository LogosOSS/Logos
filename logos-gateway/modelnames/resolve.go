// Package modelnames resolves model identifiers and aliases advertised by Logos.
package modelnames

import (
	"strconv"
	"strings"
)

type Named interface{ ModelNames() (string, []string) }

var plannerReplacer = strings.NewReplacer("/", "_", ":", "_", " ", "_")

func planner(s string) string { return strings.ToLower(plannerReplacer.Replace(strings.TrimSpace(s))) }

func Resolve[T Named](all []T, requested string) []T {
	matches, ambiguous := resolveExact(all, requested)
	if !ambiguous && len(matches) == 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(requested)), "claude-") {
		matches, _ = resolveExact(all, strings.TrimSpace(requested)[len("claude-"):])
	}
	return matches
}

func resolveExact[T Named](all []T, requested string) ([]T, bool) {
	name := strings.ToLower(strings.TrimSpace(requested))
	if name == "" {
		return nil, false
	}
	known := map[string]bool{}
	if strings.HasPrefix(name, "planner-") {
		for _, d := range all {
			canonical, aliases := d.ModelNames()
			known[strings.ToLower(canonical)] = true
			known[planner(canonical)] = true
			for _, alias := range aliases {
				known[strings.ToLower(strings.TrimSpace(alias))] = true
				known[planner(alias)] = true
			}
		}
	}
	best := 5
	chosen := ""
	ambiguous := false
	for _, d := range all {
		rank := 5
		original, aliases := d.ModelNames()
		canonical := strings.ToLower(original)
		if canonical == name {
			rank = 0
		} else {
			for _, alias := range aliases {
				if strings.ToLower(strings.TrimSpace(alias)) == name {
					rank = 1
					break
				}
			}
			sanitized := planner(canonical)
			if rank > 1 && (name == sanitized || name == "planner-"+sanitized) {
				rank = 2
			}
			if rank > 2 {
				if suffix, ok := strings.CutPrefix(name, "planner-"+sanitized+"-"); ok && !known[sanitized+"-"+suffix] {
					if n, err := strconv.ParseUint(suffix, 10, 31); err == nil && n >= 2 {
						rank = 3
					}
				}
			}
		}
		if rank < best {
			best = rank
			chosen = original
			ambiguous = false
		} else if rank == best && rank < 5 && chosen != original {
			ambiguous = true
		}
	}
	if ambiguous || best == 5 {
		return nil, ambiguous
	}
	var matches []T
	for _, d := range all {
		if canonical, _ := d.ModelNames(); canonical == chosen {
			matches = append(matches, d)
		}
	}
	return matches, false
}
