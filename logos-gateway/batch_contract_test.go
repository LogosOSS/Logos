package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type batchRoleCheck struct {
	priceStub
	checks int
	allow  bool
}

func (s *batchRoleCheck) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *batchRoleCheck) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "u.role IN") || len(args) != 1 || args[0].Value != int64(7) {
		return nil, errors.New("unexpected query")
	}
	s.checks++
	return &stubResult{value: s.allow}, nil
}

type batchBodyProbe struct{ reads int }

func (r *batchBodyProbe) Read([]byte) (int, error) { r.reads++; return 0, errors.New("upload failed") }

func TestBatchAuthorizationBeforeBody(t *testing.T) {
	a, _ := newTestKeyAdmission(t, func(_ context.Context, key string) (int64, error) {
		if key != "fixture" {
			return 0, sql.ErrNoRows
		}
		return 7, nil
	})
	roles := &batchRoleCheck{}
	db := sql.OpenDB(roles)
	defer db.Close()
	g := Gateway{db: db, admission: a}
	for _, prefix := range []string{"/v1", "/openai", "/jobs/v1", "/jobs/openai", "/openai/v1", "/jobs/openai/v1"} {
		t.Run(prefix, func(t *testing.T) {
			for _, tc := range []struct {
				key                 string
				allowed             bool
				code, checks, reads int
			}{{"invalid", false, 401, 0, 0}, {"fixture", false, 403, 1, 0}, {"fixture", true, 400, 1, 1}, {"fixture", false, 403, 1, 0}} {
				roles.allow = tc.allowed
				probe := new(batchBodyProbe)
				req := httptest.NewRequest(http.MethodPost, prefix+"/batches", probe)
				req.Header.Set("Authorization", "Bearer "+tc.key)
				req.Header.Set("X-Logos-Role", "app_admin")
				rec := httptest.NewRecorder()
				before := roles.checks
				g.ServeHTTP(rec, req)
				if rec.Code != tc.code || probe.reads != tc.reads || roles.checks-before != tc.checks {
					t.Errorf("role allowed=%t: HTTP %d checks=%d reads=%d, want %d/%d/%d", tc.allowed, rec.Code, roles.checks-before, probe.reads, tc.code, tc.checks, tc.reads)
				}
				if tc.code == 403 && !strings.Contains(rec.Body.String(), "batch_admin_required") {
					t.Error("missing role error")
				}
			}
		})
	}
}

func TestBatchRouteScope(t *testing.T) {
	for _, path := range []string{"v1/chat/completions", "v1/completions", "v1/embeddings", "v1/responses", "v1/audio/transcriptions", "v1/models", "v1/files_backup", "v1/mybatches", "v1/batch", "v2/batches", "v2/files", "jobs/v2/batches", "v2/embed", "pooling", ""} {
		if isBatchRoute(path) {
			t.Errorf("treated %q as a batch request", path)
		}
	}
	for _, path := range []string{"v1/batches/example/unknown", "v1/files/example/unknown", "v1/batches/example/cancel/extra", "v1/batch", "v1/chat/completions", "", "v2/files", "jobs/v2/batches"} {
		_, err := parseBatchRoute(path, "POST")
		checkBatchFailure(t, err, 404, "unknown_batch_route")
	}
}

func checkBatchFailure(t *testing.T, err error, want int, code string) {
	t.Helper()
	var f *batchError
	if !errors.As(err, &f) || f.status != want || f.code != code {
		t.Errorf("got %v, want %d %s", err, want, code)
	}
}

func TestBatchOperationMirrors(t *testing.T) {
	for _, prefix := range []string{"v1", "/v1", "/openai", "/openai/v1", "/jobs/v1", "/jobs/openai", "/jobs/openai/v1"} {
		for _, tc := range []struct {
			method, path string
			want         batchRoute
		}{
			{"GET", "files", batchRoute{resource: "files"}},
			{"POST", "files", batchRoute{resource: "files"}},
			{"GET", "files/f", batchRoute{resource: "files", id: "f"}},
			{"DELETE", "files/f", batchRoute{resource: "files", id: "f"}},
			{"GET", "files/f/content", batchRoute{"files", "f", "content"}},
			{"GET", "batches", batchRoute{resource: "batches"}},
			{"POST", "batches", batchRoute{resource: "batches"}},
			{"GET", "batches/b", batchRoute{resource: "batches", id: "b"}},
			{"POST", "batches/b/cancel", batchRoute{"batches", "b", "cancel"}},
		} {
			path := prefix + "/" + tc.path
			op, err := parseBatchRoute(path, tc.method)
			if !isBatchRoute(path) || err != nil || op != tc.want {
				t.Errorf("%s %s => %v %v", tc.method, path, op, err)
			}
		}
	}
}

func TestBatchInputDiagnostics(t *testing.T) {
	const line = `{"custom_id":"same","url":"/v1/responses","body":{"model":"example"}}`
	for _, raw := range []string{"not json", `["not an object"]`, `{"url":"/v1/responses","body":{"model":"example"}}`, `{"custom_id":"a","url":"/v1/responses"}`} {
		_, err := inspectBatchLines([]byte(raw), nil)
		checkBatchFailure(t, err, 400, "invalid_batch_line")
	}
	_, err := inspectBatchLines([]byte("\n \n"), nil)
	checkBatchFailure(t, err, 400, "empty_batch_file")
	_, err = inspectBatchLines([]byte(strings.Replace(line, "responses", "files", 1)), nil)
	checkBatchFailure(t, err, 400, "unsupported_batch_endpoint")
	for _, ref := range []string{`"previous_response_id":"old"`, `"conversation":"old"`, `"input":[{"type":"item_reference","id":"old"}]`} {
		raw := strings.Replace(line, `"model":`, ref+`,"model":`, 1)
		_, err = inspectBatchLines([]byte(raw), nil)
		checkBatchFailure(t, err, 400, "invalid_batch_line")
	}
	_, err = inspectBatchLines([]byte(line+"\n"+line), nil)
	checkBatchFailure(t, err, 400, "invalid_batch_line")
	if err == nil || !strings.Contains(err.Error(), "same") {
		t.Error("missing duplicate custom_id")
	}
	t.Setenv("LOGOS_MAX_BATCH_REQUESTS", "2")
	_, err = inspectBatchLines([]byte(line+"\n"+strings.Replace(line, "same", "b", 1)+"\n"+strings.Replace(line, "same", "c", 1)), nil)
	checkBatchFailure(t, err, 400, "batch_file_too_many_requests")
}

func TestBatchURLAndHeaderVariants(t *testing.T) {
	t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "")
	const query = "after=start&limit=2"
	for _, tc := range []struct{ kind, base, want string }{
		{"", "https://synthetic.example/v1", "https://synthetic.example/v1/files/id/content?" + query},
		{"", "https://synthetic.example", "https://synthetic.example/v1/files/id/content?" + query},
		{"azure", "https://synthetic.example/openai/deployments/m", "https://synthetic.example/openai/v1/files/id/content?" + query},
	} {
		got, err := (batchProvider{base: tc.base, kind: tc.kind}).requestURL("files", "id", "content", query)
		if err != nil || got != tc.want {
			t.Errorf("URL %s: %v", got, err)
		}
	}
	_, err := (batchProvider{}).requestURL("files", "", "", "")
	checkBatchFailure(t, err, 502, "batch_upstream_unreachable")
	t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "new")
	azure := batchProvider{kind: "azure", base: "https://synthetic.example"}
	url, err := azure.requestURL("batches", "", "", "api-version=old")
	if err != nil || url != "https://synthetic.example/openai/batches?api-version=old" {
		t.Fatal(url, err)
	}
	req := httptest.NewRequest("GET", url, nil)
	checkBatchFailure(t, azure.authorize(req), 502, "batch_upstream_unreachable")
	if err := (batchProvider{}).authorize(req); err != nil || len(req.Header) > 0 {
		t.Fatal(err, req.Header)
	}
	p := batchProvider{secret: "fixture", auth: "X-Custom-Key", format: "test {}"}
	if err := p.authorize(req); err != nil || req.Header.Get("X-Custom-Key") != "test fixture" {
		t.Fatal(err)
	}
}

func TestBatchEndpointAndModelRewrite(t *testing.T) {
	for _, azure := range []bool{false, true} {
		name, endpoint := "Example", "/v1/chat/completions"
		if azure {
			name, endpoint = "deployment", "/chat/completions"
		}
		const raw = `{"custom_id":"line","url":"/v1/chat/completions","body":{"model":"Example"}}`
		models := map[string]batchModel{"example": {name: "Example", azureName: "deployment"}}
		b, err := rewriteBatch([]byte(raw), models, azure)
		line := parseObject(b)
		if err != nil || batchText(line["url"]) != endpoint || batchText(parseObject(line["body"])["model"]) != name {
			t.Fatalf("rewritten %s: %v", b, err)
		}
		_, err = rewriteBatch([]byte(raw), nil, azure)
		checkBatchFailure(t, err, 403, "model_not_permitted")
		if err == nil || !strings.Contains(err.Error(), "Example") {
			t.Error("missing denied model name")
		}
	}
}

func TestBatchUpstreamFailure(t *testing.T) {
	g := Gateway{}
	p := batchProvider{base: "https://synthetic.example"}
	g.client.Transport = relayRoundTripper(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })
	_, err := g.batchCall(t.Context(), p, "GET", "files", "input", "content", "", nil, "")
	checkBatchFailure(t, err, 502, "batch_upstream_unreachable")
	for _, code := range []int{404, 503} {
		g.client.Transport = relayRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(fmt.Sprintf("error %d", code)))}, nil
		})
		_, err = g.batchContent(t.Context(), p, "input")
		checkBatchFailure(t, err, 502, "batch_upstream_unreachable")
	}
}
