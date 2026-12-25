package main

import (
	"net/http"
	"strings"

	"logos.local/orchestrator/protocols"
)

// Traefik leaves /api intact on its fallback router. Only these public GET
// routes belong to that fallback. Worker and model traffic have dedicated
// routers, and internal handlers must never be reached through this prefix.
func publicAPIAliases(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path != "/api" && !strings.HasPrefix(path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !protocols.Canonical(r) {
			http.NotFound(w, r)
			return
		}
		switch target := strings.TrimPrefix(path, "/api"); target {
		case "/health", "/docs", "/docs/oauth2-redirect", "/redoc", "/openapi.json":
			alias := r.Clone(r.Context())
			alias.URL.Path, alias.URL.RawPath = target, ""
			alias.RequestURI = alias.URL.RequestURI()
			next.ServeHTTP(w, alias)
		default:
			http.NotFound(w, r)
		}
	})
}
