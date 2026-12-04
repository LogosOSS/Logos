package protocols

import (
	"iter"
	"net/http"
	"path"
	"strings"

	"logos.local/orchestrator/identity"
)

// LocalOperations names only inference operations supported by the worker bridge.
// Version-one operations have an /openai mirror. Unversioned vLLM operations are synchronous.
func LocalOperations() []string {
	return []string{
		"v1/chat/completions", "v1/completions", "v1/embeddings", Responses, Messages,
		"v1/systemone", "v1/rerank", "v1/score", "v1/audio/transcriptions", "v1/audio/translations", "v1/audio/speech",
		"v2/embed", "v2/rerank", "pooling", "score", "rerank", "classify", "tokenize", "detokenize",
	}
}

// LocalRoutes yields each public URI and the exact operation sent to the lane.
func LocalRoutes(jobs bool) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		prefix := "/"
		if jobs {
			prefix = "/jobs/"
		}
		for _, op := range LocalOperations() {
			if jobs && !strings.Contains(op, "/") {
				continue
			}
			if !yield(prefix+op, op) {
				return
			}
			if alias, ok := strings.CutPrefix(op, "v1/"); ok && !yield(prefix+"openai/"+alias, op) {
				return
			}
		}
	}
}

// LocalOperation accepts only declared public routes and does not normalize user input.
func LocalOperation(uri string) (string, bool) {
	for public, operation := range LocalRoutes(false) {
		if public == uri {
			return operation, true
		}
	}
	return "", false
}

func publicInferencePath(p string) bool {
	root, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	switch root {
	case "v1", "v2", "jobs", "openai", "pooling", "score", "rerank", "classify", "tokenize", "detokenize":
		return true
	}
	return false
}

// CanonicalPublicPaths runs before Go's ServeMux to keep ambiguous inference URLs
// from being redirected to a different operation before authentication.
func CanonicalPublicPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method == http.MethodPost && (publicInferencePath(p) || publicInferencePath(path.Clean(p))) && !Canonical(r) {
			identity.PublicError(w, http.StatusNotFound, "Not found")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func Canonical(r *http.Request) bool {
	raw, _, _ := strings.Cut(r.RequestURI, "?")
	if strings.Contains(raw, "%") || strings.Contains(r.URL.RawPath, "%") {
		return false
	}
	for _, c := range r.URL.Path {
		if c == '\\' || c == '%' || c < 32 || (c >= 127 && c <= 159) {
			return false
		}
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(r.URL.Path, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
