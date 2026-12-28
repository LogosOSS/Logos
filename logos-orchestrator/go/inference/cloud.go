package inference

import (
	"net/http"
	"strconv"
	"strings"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

func (a *API) forwardCloud(w http.ResponseWriter, r *http.Request, keyID int, p map[string]any, upload *protocols.Upload, requested string, d deployment) {
	if a.Gateway == nil || strings.HasPrefix(strings.ToLower(d.name), "logos-v") {
		identity.PublicError(w, 503, "Cloud routing unavailable")
		return
	}
	// The gateway revalidates the named, policy-filtered deployment and
	// owns the ledger for the entire call, including partial streams.
	forwarded := r.Clone(r.Context())
	if err := protocols.ForwardBody(forwarded, p, upload, d.name, false); err != nil {
		identity.PublicError(w, 400, "Invalid inference request")
		return
	}
	if d.pinCloud {
		forwarded.Header.Set("X-Logos-Provider", strconv.FormatInt(d.provider, 10))
		if d.azureRoute != "" {
			w = &quotaResponse{ResponseWriter: w, capacity: &a.azure, target: azureTarget{d.provider, d.azureRoute}}
		}
	}
	if strings.TrimSpace(requested) == "" || protocols.VirtualModel(requested) {
		a.Gateway.ServeSelected(w, forwarded, keyID, d.name)
		return
	}
	a.Gateway.ServeHTTP(w, forwarded)
}
