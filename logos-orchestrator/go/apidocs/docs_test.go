package apidocs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestDocumentExposureAndConfiguredServers(t *testing.T) {
	for _, test := range []struct {
		enabled, domain string
		active          bool
	}{
		{"", "", false}, {"false", "example.test", false}, {" ON ", "localhost", true}, {"true", "docs.example.test", true},
	} {
		mux := http.NewServeMux()
		if e := Routes(mux, test.enabled, test.domain); e != nil {
			t.Fatal(e)
		}
		for path, match := range map[string]string{"/openapi.json": "LogosApiKey", "/docs": "ui.initOAuth({})", "/docs/oauth2-redirect": "swaggerUIRedirectOauth2", "/redoc": "spec-url=\"/openapi.json\""} {
			for _, method := range []string{"GET", "HEAD"} {
				req := httptest.NewRequest(method, "http://untrusted.invalid"+path, nil)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				if !test.active {
					if w.Code != 404 {
						t.Fatal(path, w.Code)
					}
					continue
				}
				n, e := strconv.Atoi(w.Header().Get("Content-Length"))
				if e != nil || n == 0 || w.Code != 200 || method == "HEAD" && w.Body.Len() != 0 {
					t.Fatal(path, method, w.Code, n, e)
				}
				if method == "HEAD" {
					continue
				}
				if w.Body.Len() != n || !strings.Contains(w.Body.String(), match) {
					t.Fatal(path, n, w.Body.Len())
				}
				if path != "/openapi.json" {
					if w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
						t.Fatal(path, w.Header())
					}
					continue
				}
				var spec struct {
					Servers []struct{ URL string }
					Paths   map[string]map[string]struct{ Security []map[string]any }
				}
				if e := json.Unmarshal(w.Body.Bytes(), &spec); e != nil {
					t.Fatal(e)
				}
				if w.Header().Get("Content-Type") != "application/json" || len(spec.Paths) == 0 || spec.Paths["/metrics"]["get"].Security[0]["PrometheusApiKey"] == nil {
					t.Fatal(w.Header())
				}
				if test.domain == "localhost" {
					if len(spec.Servers) != 1 || spec.Servers[0].URL != "/" {
						t.Fatal(spec.Servers)
					}
				} else if len(spec.Servers) != 2 || spec.Servers[0].URL != "https://"+test.domain || spec.Servers[1].URL != "https://"+test.domain+":8080" {
					t.Fatal(spec.Servers)
				}
			}
		}
	}
}
