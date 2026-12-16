package protocols

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPublicRouteMirrorsAndWorkerOperation(t *testing.T) {
	sync, jobs := map[string]string{}, map[string]string{}
	for path, op := range LocalRoutes(false) {
		sync[path] = op
	}
	for path, op := range LocalRoutes(true) {
		jobs[path] = op
	}
	for _, op := range []string{"chat/completions", "completions", "embeddings", "messages", "responses", "rerank", "score", "systemone", "audio/translations", "audio/transcriptions", "audio/speech"} {
		for _, p := range []string{"/v1/", "/openai/"} {
			if sync[p+op] != "v1/"+op || jobs["/jobs"+p+op] != "v1/"+op {
				t.Errorf("%s%s is missing or maps to a different worker path", p, op)
			}
		}
	}
	for _, op := range []string{"v2/embed", "v2/rerank"} {
		if sync["/"+op] != op || jobs["/jobs/"+op] != op {
			t.Error(op)
		}
	}
	for _, op := range []string{"pooling", "rerank", "score", "classify", "tokenize", "detokenize"} {
		if sync["/"+op] != op || jobs["/jobs/"+op] != "" {
			t.Error(op)
		}
	}
	for _, p := range []string{"/v1/assistants", "/openai/v2/embed", "/v2/score", "/jobs/score", "/v1/models", "/openai/../v1/messages"} {
		if _, ok := LocalOperation(p); ok {
			t.Errorf("accepted %s", p)
		}
	}
}

func TestAmbiguousInferencePathsFailBeforeMuxRedirectOrAuthentication(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) })
	handler := CanonicalPublicPaths(mux)
	mirrors := []string{"/v1/", "/openai/", "/v2/", "/jobs/v1/", "/jobs/openai/", "/jobs/v2/"}
	for _, mirror := range mirrors {
		for _, suffix := range []string{"chat//completions", "./chat/completions", "other/../chat/completions", "chat/completions/", "%2e/chat/completions", "other/%2E%2e/chat/completions", "chat%2fcompletions", "%63hat/completions", "chat/%252e%252e/completions", "chat\\completions", "chat/%C2%85", ""} {
			req := httptest.NewRequest("POST", mirror+suffix, nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != 404 || w.Header().Get("Location") != "" {
				t.Errorf("%q => %d %q", req.RequestURI, w.Code, w.Header().Get("Location"))
			}
		}
	}
	for _, u := range []string{"//v1/chat/completions", "/x/../v1/chat/completions", "/tokenize/%2f", "/pooling//", "/%76%31/chat/completions"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("POST", u, nil))
		if w.Code != 404 {
			t.Error(u, w.Code)
		}
	}
	for _, decoded := range []string{"/score/a\x00b", "/score/a\u0085b"} {
		r := &http.Request{URL: &url.URL{Path: decoded}}
		if Canonical(r) {
			t.Error("accepted control character")
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions?query=%2f", nil))
	if w.Code != 401 {
		t.Error("encoded query should reach authorization", w.Code)
	}
	read := httptest.NewRequest("GET", "/v1/models/org%2Fmodel", nil)
	w = httptest.NewRecorder()
	CanonicalPublicPaths(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(r.URL.Path)) })).ServeHTTP(w, read)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "org/model") {
		t.Fatal(w.Code, w.Body.String())
	}
}
