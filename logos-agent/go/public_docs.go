package main

import (
	"embed"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

//go:embed api_docs/*
var coreDocuments embed.FS

var documentPaths = map[string]string{
	"/openapi.json":         "openapi.json",
	"/docs":                 "swagger.html",
	"/docs/oauth2-redirect": "oauth2.html",
	"/redoc":                "redoc.html",
}

var declaredPaths = func() []*regexp.Regexp {
	raw, err := coreDocuments.ReadFile("api_docs/openapi.json")
	if err != nil {
		panic(err)
	}
	var spec struct{ Paths map[string]json.RawMessage }
	if err := json.Unmarshal(raw, &spec); err != nil {
		panic(err)
	}
	var matchers []*regexp.Regexp
	param := regexp.MustCompile(`\{[^}]+\}`)
	for path := range spec.Paths {
		var pattern strings.Builder
		pattern.WriteByte('^')
		cursor := 0
		for _, span := range param.FindAllStringIndex(path, -1) {
			pattern.WriteString(regexp.QuoteMeta(path[cursor:span[0]]))
			if path[span[0]:span[1]] == "{path}" {
				pattern.WriteString(".*")
			} else {
				pattern.WriteString("[^/]+")
			}
			cursor = span[1]
		}
		pattern.WriteString(regexp.QuoteMeta(path[cursor:]))
		pattern.WriteByte('$')
		matchers = append(matchers, regexp.MustCompile(pattern.String()))
	}
	return matchers
}()

func definedCorePath(path string) bool {
	if documentPaths[path] != "" {
		return true
	}
	for _, pattern := range declaredPaths {
		if pattern.MatchString(path) {
			return true
		}
	}
	return false
}

// FastAPI's public schema and API documentation are reachable through the same
// gateway. Keep 307 redirects relative to the request origin for mounted paths.
func coreDocumentsOrRedirect(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	if file, ok := documentPaths[path]; ok {
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			reject(w, 405, "Method Not Allowed")
			return true
		}
		body, err := coreDocuments.ReadFile("api_docs/" + file)
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return true
		}
		contentType := "text/html; charset=utf-8"
		if path == "/openapi.json" {
			contentType = "application/json"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(200)
		if r.Method == "GET" {
			_, _ = w.Write(body)
		}
		return true
	}
	if len(path) > 1 && strings.HasSuffix(path, "/") && !definedCorePath(path) {
		canonical := strings.TrimRight(path, "/")
		if definedCorePath(canonical) {
			// The relative reference keeps any reverse proxy prefix. A fixed "../"
			// prefix prevents user-controlled segments from becoming authorities.
			tail := canonical[strings.LastIndexByte(canonical, '/')+1:]
			if tail == "." || tail == ".." {
				reject(w, 404, "Not Found")
				return true
			}
			target := strings.Repeat("../", len(path)-len(canonical)) + url.PathEscape(tail)
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			w.Header().Set("Location", target)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return true
		}
	}
	return false
}
