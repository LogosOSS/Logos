package main

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// The provider catalog owns cloud destinations. Only trusted inference operations can reach this
// builder; caller-supplied query parameters never become part of the destination authority.
var azureOperation = regexp.MustCompile(`^(https?://[^/]+/openai/deployments/[^/?]+)/([^?]+?)/?(?:\?(.*))?$`)
var azureResponses = regexp.MustCompile(`^(https?://[^/]+)/openai/deployments/([^/?]+)/responses(\?.*)?$`)

type queryPair struct {
	k, v   string
	equals bool
}

func queryPairs(raw string) []queryPair {
	var result []queryPair
	for s := range strings.SplitSeq(raw, "&") {
		if s != "" {
			k, v, yes := strings.Cut(s, "=")
			result = append(result, queryPair{k, v, yes})
		}
	}
	return result
}
func builderPairs(parts []queryPair, urlencode bool) string {
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteByte('&')
		}
		k, v := p.k, p.v
		if urlencode {
			k = formEncode(k)
			v = formEncode(v)
		}
		b.WriteString(k)
		if p.equals || urlencode {
			b.WriteByte('=')
			b.WriteString(v)
		}
	}
	return b.String()
}
func formEncode(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(url.QueryEscape(v), "%2A", "*"), "~", "%7E")
}

func mergeQuery(target, extra string) string {
	if strings.TrimSpace(extra) == "" {
		return target
	}
	base, old, found := strings.Cut(target, "?")
	if !found {
		return target + "?" + extra
	}
	var order []string
	override := map[string][]queryPair{}
	for _, p := range queryPairs(extra) {
		if _, ok := override[p.k]; !ok {
			order = append(order, p.k)
		}
		override[p.k] = append(override[p.k], p)
	}
	var out []queryPair
	for _, p := range queryPairs(old) {
		if _, ok := override[p.k]; !ok {
			out = append(out, p)
		}
	}
	for _, key := range order {
		out = append(out, override[key]...)
	}
	return base + "?" + builderPairs(out, false)
}

func azureVersion(operation string) string {
	switch operation {
	case "responses":
		return configured("LOGOS_AZURE_RESPONSES_API_VERSION", "2025-04-01-preview")
	case "chat/completions":
		return configured("LOGOS_AZURE_CHAT_API_VERSION", "2025-01-01-preview")
	case "audio/transcriptions", "audio/translations":
		return configured("LOGOS_AZURE_AUDIO_API_VERSION", "2025-04-01-preview")
	default:
		return ""
	}
}
func sameFamily(a, b string) bool {
	chat := func(op string) bool { return op == "chat/completions" || op == "responses" }
	audio := func(op string) bool { return op == "audio/transcriptions" || op == "audio/translations" }
	return chat(a) && chat(b) || audio(a) && audio(b)
}
func alignOperation(endpoint, operation string) string {
	match := azureOperation.FindStringSubmatch(endpoint)
	if len(match) == 0 || match[2] == operation || !sameFamily(match[2], operation) {
		return endpoint
	}
	// Keep first-seen key order. The rightmost occurrence supplies its retained value.
	var pairs []queryPair
	positions := map[string]int{}
	add := func(p queryPair) {
		if i, ok := positions[p.k]; ok {
			pairs[i] = p
		} else {
			positions[p.k] = len(pairs)
			pairs = append(pairs, p)
		}
	}
	for _, p := range queryPairs(match[3]) {
		add(p)
	}
	add(queryPair{"api-version", azureVersion(operation), true})
	return match[1] + "/" + operation + "?" + builderPairs(pairs, true)
}

func credentialTransportSecure(u *url.URL) bool {
	if u == nil || u.Hostname() == "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func (d *deployment) prepare(op, extraQuery string) error {
	endpoint := strings.TrimSpace(d.endpoint)
	if strings.HasPrefix(endpoint, "http") {
		d.target = alignOperation(endpoint, op)
	} else {
		base := strings.TrimRight(strings.TrimSpace(d.base), "/")
		if strings.HasPrefix(op, "/") {
			d.target = strings.TrimSuffix(base, "/v1") + op
		} else if strings.HasSuffix(base, "/v1") {
			d.target = base + "/" + op
		} else {
			d.target = base + "/v1/" + op
		}
	}
	if m := azureResponses.FindStringSubmatch(d.target); len(m) > 0 {
		d.target = m[1] + "/openai/responses" + m[3]
		d.azureModel = m[2]
	}
	d.target = mergeQuery(d.target, extraQuery)
	u, err := url.Parse(d.target)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("invalid catalog URL")
	}
	if strings.EqualFold(strings.TrimSpace(d.cloudKind), "anthropic") {
		if d.extraHeaders == nil {
			d.extraHeaders = make(map[string][]string)
		}
		d.extraHeaders.Set("anthropic-version", configured("LOGOS_ANTHROPIC_VERSION", "2023-06-01"))
	}
	if strings.TrimSpace(d.secret) == "" {
		return nil
	}
	if !credentialTransportSecure(u) {
		return errors.New("Provider credentials require HTTPS or loopback HTTP")
	}
	name, format := strings.TrimSpace(d.authName), d.authFormat
	if name == "" {
		if strings.EqualFold(strings.TrimSpace(d.cloudKind), "anthropic") {
			name = "x-api-key"
			if format == "" {
				format = "{}"
			}
		} else {
			name = "Authorization"
			if format == "" {
				format = "Bearer {}"
			}
		}
	} else if format == "" {
		format = "{}"
	}
	d.headerName, d.headerValue = name, strings.ReplaceAll(format, "{}", d.secret)
	return nil
}
