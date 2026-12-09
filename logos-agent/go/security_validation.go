package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type secRule func(any) (any, error)
type secField struct {
	key      string
	rule     secRule
	optional bool
	fallback any
}

func reqField(k string, r secRule) secField        { return secField{k, r, false, nil} }
func optField(k string, r secRule, v any) secField { return secField{k, r, true, v} }
func secObject(strict bool, fields ...secField) secRule {
	return func(v any) (any, error) {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("expected an object")
		}
		out := secMap{}
		for _, f := range fields {
			x, present := m[f.key]
			if !present {
				if !f.optional {
					return nil, fmt.Errorf("%s is required", f.key)
				}
				out[f.key] = f.fallback
				continue
			}
			if x == nil && f.optional && f.fallback == nil {
				out[f.key] = nil
				continue
			}
			x, err := f.rule(x)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.key, err)
			}
			out[f.key] = x
		}
		if strict {
			for k := range m {
				if _, ok := out[k]; !ok {
					return nil, fmt.Errorf("unexpected field %s", k)
				}
			}
		}
		return out, nil
	}
}
func secText(lo, hi int, options ...string) secRule {
	return func(v any) (any, error) {
		s, ok := v.(string)
		n := utf8.RuneCountInString(s)
		if !ok || n < lo || n > hi || len(options) > 0 && !slices.Contains(options, s) {
			return nil, fmt.Errorf("invalid text value")
		}
		return s, nil
	}
}
func secPattern(pattern string, lo, hi int) secRule {
	re := regexp.MustCompile(pattern)
	return func(v any) (any, error) {
		s, e := secText(lo, hi)(v)
		if e != nil || !re.MatchString(secString(s)) {
			return nil, fmt.Errorf("invalid format")
		}
		return s, nil
	}
}
func secArray(rule secRule, lo, hi int) secRule {
	return func(v any) (any, error) {
		a, ok := v.([]any)
		if !ok || len(a) < lo || len(a) > hi {
			return nil, fmt.Errorf("expected %d to %d entries", lo, hi)
		}
		out := make([]any, 0, len(a))
		for i, x := range a {
			n, e := rule(x)
			if e != nil {
				return nil, fmt.Errorf("entry %d: %w", i, e)
			}
			out = append(out, n)
		}
		return out, nil
	}
}
func secDictionary(max, keyMax int) secRule {
	return func(v any) (any, error) {
		m, ok := v.(map[string]any)
		if !ok || len(m) > max {
			return nil, fmt.Errorf("invalid mapping size")
		}
		for k, v := range m {
			if k == "" || utf8.RuneCountInString(k) > keyMax {
				return nil, fmt.Errorf("invalid key")
			}
			if _, e := secText(0, 200)(v); e != nil {
				return nil, e
			}
		}
		return m, nil
	}
}
func secBool(v any) (any, error) {
	if b, ok := v.(bool); ok {
		return b, nil
	}
	switch strings.ToLower(fmt.Sprint(v)) {
	case "1", "true", "on", "yes", "y", "t":
		return true, nil
	case "0", "false", "off", "no", "n", "f":
		return false, nil
	}
	return nil, fmt.Errorf("expected a boolean")
}
func secDate(v any) (any, error) {
	t, e := time.Parse(time.RFC3339Nano, secString(v))
	if e != nil {
		return nil, fmt.Errorf("provide a timestamp with timezone")
	}
	return t.UTC(), nil
}
func secObserved(v any) (any, error) {
	t, e := secDate(v)
	if e != nil {
		return nil, e
	}
	if t.(time.Time).After(time.Now().Add(5 * time.Minute)) {
		return nil, fmt.Errorf("timestamp lies in the future")
	}
	return t, nil
}
func secID(v any) (any, error) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		s = x.String()
	case int64:
		s = strconv.FormatInt(x, 10)
	default:
		return nil, fmt.Errorf("expected integer ID")
	}
	n, e := strconv.ParseInt(s, 10, 64)
	if e != nil || n < 1 {
		return nil, fmt.Errorf("expected positive integer ID")
	}
	return n, nil
}
func secURL(v any) (any, error) {
	x, e := secText(1, 2000)(v)
	u, err := url.Parse(secString(x))
	if e != nil || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("Source must be an HTTPS URL without credentials")
	}
	return x, nil
}

var secSlugPattern = secPattern(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}$`, 3, 140)

func secSlug(v any) (any, error) {
	x, e := secSlugPattern(v)
	s := secString(x)
	_, repo, _ := strings.Cut(s, "/")
	if e != nil || repo == "." || repo == ".." || strings.HasSuffix(repo, ".git") {
		return nil, fmt.Errorf("use owner/repository without .git")
	}
	return strings.ToLower(s), nil
}

var secBranchPattern = secPattern(`^[A-Za-z0-9][A-Za-z0-9/_.-]*$`, 1, 128)

func secBranch(v any) (any, error) {
	s, e := secBranchPattern(v)
	x := secString(s)
	if e != nil || strings.Contains(x, "..") || strings.Contains(x, "//") || strings.HasSuffix(x, "/") || strings.HasSuffix(x, ".") || strings.HasSuffix(x, ".lock") {
		return nil, fmt.Errorf("invalid branch")
	}
	return s, nil
}
func secTrim(lo, hi int) secRule {
	return func(v any) (any, error) { return secText(lo, hi)(strings.TrimSpace(secString(v))) }
}
func secCommand(v any) (any, error) {
	s, e := secText(1, 4000)(v)
	x := strings.TrimSpace(secString(s))
	if e != nil || x == "" || strings.ContainsRune(x, 0) {
		return nil, fmt.Errorf("a build and test command is required")
	}
	return x, nil
}

var secLabels = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func secHostname(v any) (any, error) {
	host := strings.ToLower(strings.TrimSpace(secString(v)))
	if len(host) > 253 {
		return nil, fmt.Errorf("host key must be a hostname")
	}
	for _, x := range strings.Split(host, ".") {
		if !secLabels.MatchString(x) {
			return nil, fmt.Errorf("host key must be a hostname")
		}
	}
	return host, nil
}

var secDigest = secPattern(`^sha256:[a-f0-9]{64}$`, 71, 71)
var secOS = secObject(true, optField("id", secText(0, 64), nil), optField("version_id", secText(0, 64), nil), optField("arch", secText(0, 32), nil), optField("pretty_name", secText(0, 200), nil))
var secDocker = secObject(true, optField("version", secText(0, 64), nil), optField("state", secText(0, 64), nil))
var secRefs = secArray(secText(0, 500), 0, 20)
var secContainer = secObject(true, optField("published_ports", secPortList, nil), optField("networks", secNetworkList, nil), reqField("name", secText(1, 200)), reqField("image_id", secDigest), optField("image_ref", secText(0, 500), nil), optField("repo_digests", secRefs, []any{}), optField("compose_project", secText(0, 200), nil), optField("compose_service", secText(0, 200), nil))
var secHost = secObject(true, optField("firewall", secFirewall, nil), reqField("key", secHostname), reqField("kind", secText(1, 8, "vm", "physical")), reqField("display_name", secText(1, 200)), optField("coverage", secText(1, 20, "not_covered", "ok", "stale", "failed"), "not_covered"), optField("groups", secDictionary(8, 64), secMap{}), optField("inventory_ref", secText(0, 200), nil), optField("coverage_reason", secText(0, 200), nil), optField("os", secOS, nil), optField("kernel", secText(0, 200), nil), optField("packages", secDictionary(300, 200), secMap{}), optField("docker", secDocker, nil), optField("containers", secArray(secContainer, 0, 300), []any{}))
var secImage = secObject(true, reqField("image_id", secDigest), reqField("scan", secText(1, 8, "scanned", "gap")), optField("gap_reason", secText(0, 200), nil), optField("scanned_at", secDate, nil), optField("repositories", secRefs, []any{}))
var secVuln = secObject(false, reqField("VulnerabilityID", secPattern(`^[A-Za-z0-9][A-Za-z0-9._:-]{1,99}$`, 2, 100)), reqField("PkgName", secText(1, 300)), reqField("InstalledVersion", secText(0, 300)), reqField("Severity", secPattern(`(?i)^(UNKNOWN|LOW|MEDIUM|HIGH|CRITICAL)$`, 1, 8)), optField("FixedVersion", secText(0, 300), ""), optField("Title", secText(0, 1000), ""), optField("Description", secText(0, 16000), ""))
var secScanResult = secObject(false, reqField("Target", secText(0, 1000)), optField("Vulnerabilities", secArray(secVuln, 0, 5000), []any{}))
var secReport = secObject(false, optField("Results", secArray(secScanResult, 0, 100), []any{}))
var secRatings = []string{"urgent", "unconfirmed", "relevant", "low", "not_relevant"}
var secSeverities = []string{"UNKNOWN", "LOW", "MEDIUM", "HIGH", "CRITICAL"}
var secRules = map[string]secRule{
	"createNote": secNote, "updateNote": secNote,
	"enroll":    secObject(false, reqField("repo_slug", secSlug), optField("branch", secBranch, "main"), reqField("verification_command", secCommand)),
	"incident":  secObject(false, reqField("advisory_id", secPattern(`^[A-Za-z0-9_.-]+$`, 5, 100)), reqField("title", secText(8, 300)), reqField("severity", secText(1, 8, "high", "critical")), reqField("summary", secText(20, 16000)), reqField("importance", secText(20, 2000)), reqField("source_url", secURL), optField("known_exploited", secBool, false), optField("upstream_repositories", secArray(secSlug, 0, 10), []any{})),
	"act":       secObject(false, reqField("action", secText(1, 12, "recheck", "resolve")), reqField("reason", secText(20, 2000))),
	"answer":    secObject(true, reqField("question", secTrim(20, 2000)), reqField("answer", secTrim(20, 2000))),
	"override":  secObject(true, reqField("rating", secText(1, 20, secRatings...)), reqField("reason", secTrim(20, 2000))),
	"inventory": secObject(true, reqField("source", secPattern(`^[A-Za-z0-9][A-Za-z0-9._-]*$`, 1, 100)), reqField("observed_at", secObserved), reqField("complete", secBool), reqField("hosts", secArray(secHost, 0, 2000)), optField("images", secArray(secImage, 0, 5000), []any{})),
	"scan":      secObject(false, optField("repository_id", secID, nil), optField("image_digest", secDigest, nil), optField("host", secHostname, nil), reqField("scanned_at", secObserved), reqField("report", secReport)),
}

func secUnique(list []secMap, key string) error {
	seen := map[string]bool{}
	for _, v := range list {
		k := secString(v[key])
		if seen[k] {
			return fmt.Errorf("duplicate %s", key)
		}
		seen[k] = true
	}
	return nil
}
func secValidate(action string, body any) (secMap, error) {
	v, e := secRules[action](body)
	if e != nil {
		return nil, e
	}
	m := secObj(v)
	switch action {
	case "incident":
		m["advisory_id"] = strings.ToUpper(secString(m["advisory_id"]))
		seen := map[string]bool{}
		repos := []string{}
		for _, slug := range secStrings(m["upstream_repositories"]) {
			if !seen[slug] {
				repos = append(repos, slug)
				seen[slug] = true
			}
		}
		m["upstream_repositories"] = repos
	case "scan":
		if (m["host"] == nil) == (m["image_digest"] == nil) {
			return nil, fmt.Errorf("Provide exactly one of image_digest and host")
		}
		if m["host"] != nil && m["repository_id"] != nil {
			return nil, fmt.Errorf("A host scan cannot carry a repository_id")
		}
		n := 0
		for _, r := range secDocs(secObj(m["report"])["Results"]) {
			for _, f := range secDocs(r["Vulnerabilities"]) {
				f["Severity"] = strings.ToUpper(secString(f["Severity"]))
				n++
			}
		}
		if n > 20000 {
			return nil, fmt.Errorf("Send at most 20000 vulnerability rows per request")
		}
	case "inventory":
		hosts := secDocs(m["hosts"])
		if e = secUnique(hosts, "key"); e != nil {
			return nil, e
		}
		if e = secUnique(secDocs(m["images"]), "image_id"); e != nil {
			return nil, e
		}
		for _, h := range hosts {
			if e = secUnique(secDocs(h["containers"]), "name"); e != nil {
				return nil, e
			}
		}
	}
	return m, nil
}
