// Package batchapi exposes the gateway's batch implementation at the
// orchestrator URLs used by older service clients.
package batchapi

import (
	"net/http"
	"strings"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
)

type API struct {
	Auth    *identity.Public
	Keys    identity.BatchKeyStore
	Gateway *gatewayclient.Proxy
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
	if _, ok := a.Auth.AuthenticateBatch(w, r, a.Keys); !ok {
		return
	}
	if a.Gateway == nil {
		identity.PublicError(w, 503, "Batch API gateway unavailable")
		return
	}
	// Older orchestrator clients also send the API key without a scheme.
	// The gateway expects Authorization in bearer form on the second hop.
	if value := strings.TrimSpace(r.Header.Get("Authorization")); value != "" && !strings.HasPrefix(strings.ToLower(value), "bearer ") {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+value)
	}
	a.Gateway.ServeHTTP(w, r)
}
