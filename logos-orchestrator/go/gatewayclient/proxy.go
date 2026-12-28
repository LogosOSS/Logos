// Package gatewayclient connects orchestrator HTTP operations to the internally
// configured inference gateway.
package gatewayclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	"logos.local/gateway/credentials"
	"logos.local/orchestrator/identity"
)

type Proxy struct{ http.Handler }

type selectedModel struct{}

// ServeSelected marks only policy-selected traffic for effort adaptation.
// Incoming request headers cannot supply this marker.
func (p *Proxy) ServeSelected(w http.ResponseWriter, r *http.Request, key int, model string) {
	tag := credentials.SelectionTag(key, model, os.Getenv("LOGOS_INTERNAL_SECRET"))
	p.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), selectedModel{}, tag)))
}

func New(raw string) (*Proxy, error) {
	if raw == "" {
		return nil, nil
	}
	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" || strings.Trim(target.Path, "/") != "" {
		return nil, errors.New("LOGOS_INFERENCE_GATEWAY_URL must be an HTTP service origin")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 10 * time.Minute
	proxy := &httputil.ReverseProxy{Transport: transport, FlushInterval: -1, Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		received := p.Out.Header
		p.Out.Header = make(http.Header)
		// Grant and maintenance headers belong to the trusted gateway-to-worker
		// protocols. The public operations carry only their own request fields.
		for _, name := range []string{"Authorization", "Logos_Key", "Logos-Key", "Logos-Context", "Logos_context", "X-Logos-Workflow-Tag", "Logos-Workflow-Tag", "Logos-Logging", "Logos_Logging", "Content-Type", "Content-Encoding", "Accept", "Accept-Encoding", "User-Agent", "X-Logos-Provider", "X-Logos-Batch-Execution", "Anthropic-Version", "Anthropic-Beta", "Idempotency-Key"} {
			for _, value := range received.Values(name) {
				p.Out.Header.Add(name, value)
			}
		}
		if tag, _ := p.In.Context().Value(selectedModel{}).(string); tag != "" {
			p.Out.Header.Set(credentials.SelectionHeader, tag)
		}
		p.Out.Trailer = nil
	}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		identity.PublicError(w, http.StatusBadGateway, "Inference gateway unavailable")
	}}
	return &Proxy{proxy}, nil
}
