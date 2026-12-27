package nightly

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestPublicDatasetDirectoryNeverInheritsOperatorCredentials(t *testing.T) {
	calls := 0
	api := API{Secret: "operator", DatasetClient: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "GET" || req.Header.Get("Authorization") != "" || req.URL.Scheme != "https" {
			t.Fatal(req.Method, req.Header, req.URL)
		}
		res := &http.Response{StatusCode: 200, Header: make(http.Header)}
		var body string
		switch req.URL.Host + req.URL.Path {
		case "huggingface.co/api/datasets":
			if req.URL.Query().Get("search") != "A & B" || req.URL.Query().Get("cursor") != "old" {
				t.Fatal(req.URL)
			}
			res.Header.Set("Link", `<https://huggingface.co/api/datasets?cursor=a%2Bb>; rel="next"`)
			body = `[{"id":"visible"},{"id":"hidden","private":true},{"id":"restricted","gated":"manual"}]`
		case "datasets-server.huggingface.co/splits":
			body = `{"splits":[{"config":"secondary","split":"train"},{"config":"main","split":"test"}]}`
		case "datasets-server.huggingface.co/first-rows":
			if req.URL.Query().Get("config") != "main" || req.URL.Query().Get("split") != "test" {
				t.Fatal(req.URL)
			}
			body = fmt.Sprintf(`{"features":[{"name":"prompt","type":{"dtype":"string"}},{"name":"label","type":{"dtype":"int64"}},{"name":"photo","type":{"_type":"Image"}}],"rows":[{"row_idx":3,"truncated_cells":["label"],"row":{"prompt":%q,"photo":"private-media","label":{"id":2}}}]}`, strings.Repeat("ü", 2001))
		default:
			t.Fatal("unexpected external origin", req.URL)
		}
		res.Body = io.NopCloser(strings.NewReader(body))
		return res, nil
	})}}
	mux := http.NewServeMux()
	api.Routes(mux)
	for _, c := range []struct{ path, body, want string }{
		{"search", `{"query":"A & B","cursor":"old"}`, `"next_cursor":"a+b"`},
		{"metadata", `{"dataset":"some/dataset"}`, `"truncated_columns":["prompt","label"]`},
	} {
		r := httptest.NewRequest("POST", "/internal/model_benchmarks/datasets/"+c.path, strings.NewReader(c.body))
		r.Header.Set("Authorization", "Bearer operator")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), c.want) || strings.Contains(w.Body.String(), "private-media") || strings.Contains(w.Body.String(), "restricted") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if calls != 3 {
		t.Fatal(calls)
	}
}
