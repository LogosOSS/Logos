package main

import (
	"errors"
	"slices"
	"strings"
)

const requiresRemoteCode = "requires-trust-remote-code"

type modelSource struct {
	revision, codeRevision, subfolder string
	trust, invalid, invalidSubfolder  bool
}

// Subfolder segments are used both as URL components and as local paths.
func validSubfolder(folder string) bool {
	for part := range strings.SplitSeq(folder, "/") {
		if !modelPart.MatchString(part) {
			return false
		}
	}
	return true
}

// Keep the selector in the stored plan and calibration key, but never send it
// to vLLM. Validation rejects duplicates and missing values before this step.
func withoutSubfolder(args []string) []string {
	for i, arg := range args {
		flag, _, inline := strings.Cut(arg, "=")
		if strings.ReplaceAll(flag, "_", "-") == "--hf-subfolder" {
			end := i + 1
			if !inline && end < len(args) {
				end++
			}
			return slices.Concat(args[:i], args[end:])
		}
	}
	return args
}

// vLLM accepts dashes and underscores in option names. Preserve values and
// match the last occurrence, including when both argument forms are used.
func parseModelSource(args []string) modelSource {
	var source modelSource
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		flag = strings.ReplaceAll(flag, "_", "-")
		if !inline && i+1 < len(args) {
			value = args[i+1]
		}
		switch flag {
		case "--hf-subfolder":
			source.invalidSubfolder = source.invalidSubfolder || source.subfolder != "" || !validSubfolder(value)
			source.subfolder = value
		case "--revision":
			source.revision = value
		case "--code-revision":
			source.codeRevision = value
		case "--trust-remote-code":
			source.trust = true
			source.invalid = source.invalid || inline
		default:
			// A CLI abbreviation must not select code outside the reviewed pin.
			if abbreviatedSourceFlag(flag) {
				source.invalid = true
			}
		}
	}
	return source
}

func abbreviatedSourceFlag(flag string) bool {
	return strings.HasPrefix(flag, "--tr") && strings.HasPrefix("--trust-remote-code", flag) ||
		strings.HasPrefix(flag, "--rev") && strings.HasPrefix("--revision", flag) ||
		strings.HasPrefix(flag, "--code-r") && strings.HasPrefix("--code-revision", flag)
}

func (s modelSource) approved() bool {
	return s.trust && !s.invalid && len(s.revision) == 40 && objectHash.MatchString(s.revision) && s.codeRevision == s.revision
}

func (s modelSource) validate() error {
	if s.invalidSubfolder {
		return errors.New("--hf-subfolder requires one relative directory inside the model repository")
	}
	if s.invalid || s.trust && !s.approved() {
		return errors.New("--trust-remote-code requires --revision and --code-revision pinned to the same reviewed 40-character commit")
	}
	return nil
}

// An incoming lane or rollback snapshot cannot grant permission. On a
// connected worker, check the exact commit against the current model entry.
func (e *laneEngine) modelSourceLocked(name string, args []string) (modelSource, error) {
	global := parseModelSource(e.cfg.Engines.VLLM.Args)
	if global.subfolder != "" || global.invalidSubfolder {
		return modelSource{}, errors.New("--hf-subfolder is only allowed in per-model arguments")
	}
	if global.trust || global.invalid {
		return modelSource{}, errors.New("--trust-remote-code is only allowed in per-model arguments")
	}
	source := parseModelSource(args)
	if err := source.validate(); err != nil {
		return modelSource{}, err
	}
	if source.trust && e.cfg.Logos.Enabled && !e.hasApprovalLocked(name, source) {
		return modelSource{}, errors.New("remote code is not approved for this model and commit")
	}
	if source.revision == "" {
		source.revision = global.revision
	}
	if source.codeRevision == "" {
		source.codeRevision = global.codeRevision
	}
	return source, nil
}

func (e *laneEngine) hasApprovalLocked(name string, source modelSource) bool {
	for _, entry := range e.cfg.Entries {
		if entry.Name != name {
			continue
		}
		for _, fields := range []map[string]any{entry.Capability, entry.Overrides} {
			values, _ := textList(fields["extra_args"])
			if parseModelSource(values) == source {
				return true
			}
		}
	}
	return false
}
