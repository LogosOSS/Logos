// Package batchapi exposes the gateway's batch implementation at the
// orchestrator URLs used by older service clients.
package batchapi

import (
	"errors"
	"logos.local/orchestrator/identity"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

type API struct {
	auth    *identity.Public
	keys    identity.BatchKeyStore
	gateway *httputil.ReverseProxy
}

func New(raw string, auth *identity.Public, keys identity.BatchKeyStore) (*API, error) {
	a := &API{auth: auth, keys: keys}
	if raw == "" {
		return a, nil
	}
	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" || strings.Trim(target.Path, "/") != "" {
		return nil, errors.New("LOGOS_INFERENCE_GATEWAY_URL must be an HTTP service origin")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 10 * time.Minute
	a.gateway = &httputil.ReverseProxy{Transport: transport, Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		// The gateway accepts special service-to-service headers for other
		// endpoints. Forward only the batch protocol and caller credentials.
		p.Out.Header = make(http.Header)
		for _, name := range []string{"Authorization", "Logos_Key", "Logos-Key", "Policy", "Logos-Logging", "Logos_Logging", "Content-Type", "Content-Encoding", "Accept", "Accept-Encoding", "User-Agent"} {
			for _, value := range p.In.Header.Values(name) {
				p.Out.Header.Add(name, value)
			}
		}
		p.Out.Trailer = nil
	}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		identity.PublicError(w, http.StatusBadGateway, "Batch API gateway unavailable")
	}}
	return a, nil
}

func (a *API) Routes(m *http.ServeMux) {
	for _, prefix := range []string{"/v1", "/openai", "/jobs/v1", "/jobs/openai"} {
		for _, op := range []string{"GET /files", "POST /files", "GET /files/{id}", "DELETE /files/{id}", "GET /files/{id}/content", "GET /batches", "POST /batches", "GET /batches/{id}", "POST /batches/{id}/cancel"} {
			method, path, _ := strings.Cut(op, " ")
			m.HandleFunc(method+" "+prefix+path, a.serve)
		}
	}
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.EscapedPath(), "%") {
		identity.PublicError(w, 400, "Invalid batch path")
		return
	}
	if _, ok := a.auth.AuthenticateBatch(w, r, a.keys); !ok {
		return
	}
	if a.gateway == nil {
		identity.PublicError(w, 503, "Batch API gateway unavailable")
		return
	}
	a.gateway.ServeHTTP(w, r)
}
