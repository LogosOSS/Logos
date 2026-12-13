package inference

import (
	"context"
	"database/sql"
	"encoding/json"
	"logos.local/orchestrator/identity"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"logos.local/gateway/billingcounts"
)

func TestLocalNativeStreamsMatchPythonAccumulator(t *testing.T) {
	raw, err := os.ReadFile("../protocols/testdata/native.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Streams []struct {
			Name, Path, Wire, Text string
			Failed, Terminal       bool
			Usage                  map[string]json.RawMessage
			Response               map[string]any
		}
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors.Streams {
		t.Run(v.Name, func(t *testing.T) {
			for _, size := range []int{1, 3, len(v.Wire)} {
				tr := tracking{path: v.Path, full: true}
				wire := []byte(v.Wire)
				for i := 0; i < len(wire); i += size {
					if err := tr.feed(wire[i:min(len(wire), i+size)]); err != nil {
						t.Fatal(err)
					}
				}
				err := tr.end(t.Context(), nil)
				if (err == nil) != (v.Terminal && !v.Failed) || tr.terminal != v.Terminal || tr.failed != v.Failed || tr.text.String() != v.Text {
					t.Fatalf("size %d: terminal %t failed %t text %q err %v", size, tr.terminal, tr.failed, tr.text.String(), err)
				}
				expected := billingcounts.Normalize(v.Usage)
				if n, ok := billingcounts.TokenCount(v.Usage["total_tokens"]); ok {
					expected["total_tokens"] = n
				}
				if !reflect.DeepEqual(tr.counts, expected) {
					t.Errorf("counts %v; want %v", tr.counts, expected)
				}
				var response map[string]any
				if err := json.Unmarshal(tr.response, &response); err != nil || !reflect.DeepEqual(response, v.Response) {
					t.Errorf("response %s; want %v", tr.response, v.Response)
				}
			}
		})
	}
}
func TestNativeMultilineAndErrorWithNoData(t *testing.T) {
	tr := tracking{path: "v1/responses"}
	if err := tr.feed([]byte(": heartbeat\n\nevent: response.output_text.delta\ndata: {\ndata: \"delta\":\"piece\"}\n\nevent: error\n\n")); err != nil {
		t.Fatal(err)
	}
	if err := tr.end(t.Context(), nil); err == nil || tr.first == nil || len(tr.response) != 0 {
		t.Fatal(err, tr.first, string(tr.response))
	}
}

type nativeTestKeys struct{}

func (nativeTestKeys) Lookup(_ context.Context, key string) (identity.Caller, error) {
	if key != "fixture-key" {
		return identity.Caller{}, sql.ErrNoRows
	}
	return identity.Caller{ID: 19}, nil
}
func (nativeTestKeys) Agent(context.Context, int) (identity.Caller, error) {
	return identity.Caller{}, sql.ErrNoRows
}

func TestNativePublicAndQueuedRoutesRejectCrossSessionReferences(t *testing.T) {
	a := API{Auth: &identity.Public{Store: nativeTestKeys{}}}
	mux := http.NewServeMux()
	a.Routes(mux)
	for _, path := range []string{"/v1/messages", "/openai/messages", "/v1/responses", "/openai/responses"} {
		for _, auth := range []bool{false, true} {
			req := httptest.NewRequest("POST", path, strings.NewReader(`{"input":[42,{"type":"item_reference","id":"other-session"}]}`))
			if auth {
				req.Header.Set("Authorization", "Bearer fixture-key")
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if !auth && w.Code != 401 || auth && (w.Code != 400 || !strings.Contains(w.Body.String(), "item_reference")) {
				t.Errorf("%s auth=%t: %d %s", path, auth, w.Code, w.Body.String())
			}
		}
	}
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"conversation":{"id":"other-session"}} `))
	w := httptest.NewRecorder()
	a.ServeJob(w, req, identity.Caller{ID: 19})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "conversation") {
		t.Fatal(w.Code, w.Body.String())
	}
}
