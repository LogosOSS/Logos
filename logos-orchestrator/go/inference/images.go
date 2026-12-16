package inference

import (
	"net/http"
	"strconv"
	"strings"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

// Image operations are cloud-only. The gateway applies the same price and
// operation-specific usage accounting as requests arriving at its public port.
func (a *API) imageRoutes(m *http.ServeMux) {
	for _, op := range []string{"images/generations", "images/edits", "images/variations"} {
		for _, prefix := range []string{"/v1/", "/openai/", "/jobs/v1/", "/jobs/openai/"} {
			m.HandleFunc("POST "+prefix+op, func(w http.ResponseWriter, r *http.Request) {
				if !protocols.Canonical(r) {
					identity.PublicError(w, 404, "Not found")
					return
				}
				key, ok := a.Auth.Authenticate(w, r)
				if !ok {
					return
				}
				if a.Gateway == nil {
					identity.PublicError(w, 503, "Cloud routing unavailable")
					return
				}
				body, _, _, f := protocols.ReadBody(w, r, "v1/"+op)
				if f != nil {
					identity.PublicError(w, f.Code, f.Message)
					return
				}
				name, isString := body["model"].(string)
				if body["model"] != nil && !isString {
					identity.PublicError(w, 400, "model must be a string")
					return
				}
				choices, bad := a.choices(r.Context(), key, r.Header, strings.TrimSpace(name), body, "cloud")
				if bad != nil {
					identity.PublicError(w, bad.code, bad.text)
					return
				}
				q := r.Clone(r.Context())
				if choices[0].pinCloud {
					q.Header.Set("X-Logos-Provider", strconv.FormatInt(choices[0].provider, 10))
				}
				if e := protocols.ForwardBody(q, body, nil, choices[0].name, false); e != nil {
					identity.PublicError(w, 400, "Invalid inference request")
					return
				}
				a.Gateway.ServeHTTP(w, q)
			})
		}
	}
}

// Image generation tools run a second model, independently of the text deployment.
