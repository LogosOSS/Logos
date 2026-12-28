package main

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const exposedHeaders = "X-Logos-Cache, X-Logos-Cache-Entry, X-Logos-Cache-Similarity, X-Logos-Cache-Source-Model"
const corsMethods = "GET, POST, PUT, PATCH, DELETE, OPTIONS"

type originPolicy struct {
	exact       map[string]bool
	patterns    []*regexp.Regexp
	credentials bool
}

func parseOrigins(raw string) originPolicy {
	p := originPolicy{exact: map[string]bool{}, credentials: true}
	for v := range strings.SplitSeq(raw, ",") {
		origin := strings.TrimRight(strings.TrimSpace(v), "/")
		if origin == "" {
			continue
		}
		if !strings.Contains(origin, "*") {
			p.exact[strings.ToLower(origin)] = true
			continue
		}
		p.credentials = false
		expr := strings.ReplaceAll(regexp.QuoteMeta(origin), `\*`, ".*")
		// Spring's :[*] suffix accepts a port or the scheme's implicit default port.
		expr = strings.ReplaceAll(expr, `:\[.*\]`, "(:[0-9]+)?")
		p.patterns = append(p.patterns, regexp.MustCompile("(?i)^"+expr+"$"))
	}
	return p
}

func allowedCORSMethod(m string) bool {
	switch m {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return true
	}
	return false
}
func allowedCORSHeader(h string) bool {
	switch strings.ToLower(strings.TrimSpace(h)) {
	case "authorization", "content-type", "accept", "openai-organization", "openai-project", "openai-beta", "logos_key", "logos-key", "logos-logging", "logos_logging", "logos-context", "logos_context", "x-logos-workflow-tag", "logos-workflow-tag", "x-api-key", "anthropic-version", "anthropic-beta", "x-logos-provider", "x-request-id", "x-logos-batch-execution":
		return true
	}
	return false
}

func (p originPolicy) handle(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	for _, v := range []string{"Origin", "Access-Control-Request-Method", "Access-Control-Request-Headers"} {
		w.Header().Add("Vary", v)
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if u, err := url.Parse(origin); err == nil && u.Scheme == scheme && strings.EqualFold(u.Host, r.Host) && u.Path == "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		return false
	}
	accepted := p.exact[strings.ToLower(origin)]
	if !accepted {
		for _, pattern := range p.patterns {
			if pattern.MatchString(origin) {
				accepted = true
				break
			}
		}
	}
	preflight := r.Method == "OPTIONS" && r.Header.Get("Access-Control-Request-Method") != ""
	method := r.Method
	if preflight {
		method = r.Header.Get("Access-Control-Request-Method")
	}
	if !accepted || !allowedCORSMethod(method) {
		http.Error(w, "Invalid CORS request", 403)
		return true
	}
	var allowed []string
	if preflight {
		for _, line := range r.Header.Values("Access-Control-Request-Headers") {
			for h := range strings.SplitSeq(line, ",") {
				h = strings.TrimSpace(h)
				if h != "" && allowedCORSHeader(h) {
					allowed = append(allowed, h)
				}
			}
		}
		if r.Header.Get("Access-Control-Request-Headers") != "" && len(allowed) == 0 {
			http.Error(w, "Invalid CORS request", 403)
			return true
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	if p.credentials {
		w.Header().Set("Access-Control-Allow-Credentials", "true")
	}
	w.Header().Set("Access-Control-Expose-Headers", exposedHeaders)
	if !preflight {
		return false
	}
	w.Header().Set("Access-Control-Allow-Methods", corsMethods)
	if len(allowed) > 0 {
		w.Header().Set("Access-Control-Allow-Headers", strings.Join(allowed, ", "))
	}
	w.WriteHeader(200)
	return true
}

// ReverseProxy appends upstream response headers to the existing writer.
// Browsers reject a response containing two Access-Control-Allow-Origin values.
type corsResponseWriter struct {
	http.ResponseWriter
	policy http.Header
}

func preserveCORS(w http.ResponseWriter) http.ResponseWriter {
	if w.Header().Get("Access-Control-Allow-Origin") == "" {
		return w
	}
	policy := make(http.Header)
	for k, values := range w.Header() {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			policy[k] = values
		}
	}
	return &corsResponseWriter{ResponseWriter: w, policy: policy}
}

func (w *corsResponseWriter) WriteHeader(status int) {
	for k, values := range w.policy {
		w.Header()[k] = values
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *corsResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
