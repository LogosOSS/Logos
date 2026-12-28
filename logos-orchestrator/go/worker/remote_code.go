package worker

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

const (
	remoteCodeReason = "requires-trust-remote-code"
	trustFlag        = "--trust-remote-code"
	revisionFlag     = "--revision"
	codeRevisionFlag = "--code-revision"
)

var remoteCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Normalize only the flag. Option values, including model names, are opaque.
func normalizedArg(arg string) string {
	if !strings.HasPrefix(arg, "--") {
		return arg
	}
	name, value, hasValue := strings.Cut(arg, "=")
	name = strings.ReplaceAll(name, "_", "-")
	if hasValue {
		return name + "=" + value
	}
	return name
}

func extraArgs(settings map[string]any) []string {
	switch raw := settings["extra_args"].(type) {
	case []string:
		return raw
	case []any:
		args := make([]string, len(raw))
		for i, v := range raw {
			args[i] = fmt.Sprint(v)
		}
		return args
	}
	return nil
}

func optionValue(args []string, flag string) string {
	var value string
	for i, raw := range args {
		arg := normalizedArg(raw)
		switch {
		case arg == flag:
			value = ""
			if i+1 < len(args) {
				value = args[i+1]
			}
		case strings.HasPrefix(arg, flag+"="):
			value = arg[len(flag)+1:]
		}
	}
	return value
}

func hasTrustFlag(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool { return normalizedArg(arg) == trustFlag })
}

func hasInlineTrust(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(normalizedArg(arg), trustFlag+"=") })
}

func (e ConfigEntry) allowsRemoteCode() bool {
	return hasTrustFlag(extraArgs(e.Capability)) || hasTrustFlag(extraArgs(e.Overrides))
}

// Each source must stand on its own. A worker can mask the arguments from
// one source with the other, so a flag must never borrow a pin from elsewhere.
func approval(args []string) (commit, problem string) {
	if hasInlineTrust(args) {
		return "", "--trust-remote-code does not accept a value"
	}
	if !hasTrustFlag(args) {
		return "", ""
	}
	revision := optionValue(args, revisionFlag)
	if !remoteCommit.MatchString(revision) {
		return "", "--trust-remote-code needs --revision with the full 40-character commit hash that was reviewed"
	}
	if optionValue(args, codeRevisionFlag) != revision {
		return "", "--trust-remote-code needs --code-revision with the same commit hash as --revision"
	}
	return revision, ""
}

func (e ConfigEntry) pinnedCommit() string {
	// Validation covers both argument sources. An invalid one prevents
	// the worker from launching and must not export approval to peers.
	override, overrideProblem := approval(extraArgs(e.Overrides))
	capability, capabilityProblem := approval(extraArgs(e.Capability))
	if overrideProblem != "" || capabilityProblem != "" {
		return ""
	}
	return cmp.Or(override, capability)
}

func (e ConfigEntry) pinErrors() []string {
	var problems []string
	for _, source := range []map[string]any{e.Capability, e.Overrides} {
		if _, problem := approval(extraArgs(source)); problem != "" && !slices.Contains(problems, problem) {
			problems = append(problems, problem)
		}
	}
	return problems
}

func (e ConfigEntry) argumentsChanged(old ConfigEntry) bool {
	return old.Model == "" || !slices.Equal(extraArgs(old.Capability), extraArgs(e.Capability)) ||
		!slices.Equal(extraArgs(old.Overrides), extraArgs(e.Overrides))
}

func withoutApproval(args []string, removePins bool) []string {
	kept := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := normalizedArg(args[i])
		if arg == trustFlag {
			continue
		}
		key, _, inline := strings.Cut(arg, "=")
		if removePins && (key == revisionFlag || key == codeRevisionFlag) {
			if !inline {
				i++
			}
			continue
		}
		kept = append(kept, args[i])
	}
	return kept
}

func (e ConfigEntry) withdraw(commit string) (ConfigEntry, bool) {
	// An unpinned flag can only withdraw other unpinned flags.
	if !e.allowsRemoteCode() || e.pinnedCommit() != commit {
		return e, false
	}
	e.Capability, e.Overrides = maps.Clone(e.Capability), maps.Clone(e.Overrides)
	for _, source := range []map[string]any{e.Capability, e.Overrides} {
		if _, ok := source["extra_args"]; ok {
			source["extra_args"] = withoutApproval(extraArgs(source), false)
		}
	}
	return e, true
}

func (e ConfigEntry) approve(commit, replacing string) (ConfigEntry, bool) {
	// A malformed setting such as --trust-remote-code=false needs its own review.
	if hasInlineTrust(extraArgs(e.Capability)) || hasInlineTrust(extraArgs(e.Overrides)) {
		return e, false
	}
	current := optionValue(slices.Concat(extraArgs(e.Capability), extraArgs(e.Overrides)), revisionFlag)
	if !remoteCommit.MatchString(commit) || remoteCommit.MatchString(current) && current != commit && current != replacing {
		return e, false
	}
	if e.allowsRemoteCode() && current == commit {
		return e, false
	}
	// An explicit capability (even an empty list) masks overrides on the worker.
	effective := extraArgs(e.Overrides)
	if _, ok := e.Capability["extra_args"]; ok {
		effective = extraArgs(e.Capability)
		e.Capability = maps.Clone(e.Capability)
		delete(e.Capability, "extra_args")
	}
	e.Overrides = maps.Clone(e.Overrides)
	if e.Overrides == nil {
		e.Overrides = map[string]any{}
	}
	e.Overrides["extra_args"] = append(withoutApproval(effective, true), trustFlag, revisionFlag+"="+commit, codeRevisionFlag+"="+commit)
	return e, true
}
