// Package apidocs serves the opt-in public HTTP API documentation.
package apidocs

import (
	"embed"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

//go:embed *.html openapi.json
var documents embed.FS

func Routes(mux *http.ServeMux, enabled, domain string) error {
	switch strings.ToLower(strings.TrimSpace(enabled)) {
	case "1", "true", "on", "yes":
	default:
		return nil
	}
	paths := map[string]string{"/openapi.json": "openapi.json", "/docs": "docs.html", "/redoc": "redoc.html", "/docs/oauth2-redirect": "oauth.html"}
	for route, file := range paths {
		body, e := documents.ReadFile(file)
		if e != nil {
			return e
		}
		contentType := "text/html; charset=utf-8"
		if route == "/openapi.json" {
			body, e = schemaForDomain(body, domain)
			if e != nil {
				return e
			}
			contentType = "application/json"
		}
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(body)
			}
		})
	}
	return nil
}

// The deployed authority comes from trusted application configuration. A request
// Host header cannot change the URLs advertised to other clients.
func schemaForDomain(body []byte, domain string) ([]byte, error) {
	var doc map[string]json.RawMessage
	if e := json.Unmarshal(body, &doc); e != nil {
		return nil, e
	}
	if domain != "" && domain != "localhost" {
		servers := []map[string]string{
			{"url": "https://" + domain, "description": "All surfaces (default HTTPS port): /v1, /openai, /jobs, /logosdb, /metrics, /health"},
			{"url": "https://" + domain + ":8080", "description": "Completion API alias for existing clients: /v1, /openai, /jobs, /health"},
		}
		encoded, e := json.Marshal(servers)
		if e != nil {
			return nil, e
		}
		doc["servers"] = encoded
	}
	return json.Marshal(doc)
}
