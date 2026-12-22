package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

type deletionRouteStore struct {
	operatorFixture
	names             []string
	configured, reset []int64
	err               error
}

func (s *deletionRouteStore) ForgetDeletedModel(_ context.Context, name string) ([]int64, []int64, error) {
	s.names = append(s.names, name)
	return s.configured, s.reset, s.err
}

func postModelDeleted(o Operations, key, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	o.Routes(mux)
	r := httptest.NewRequest("POST", "/internal/model_deleted", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func TestModelDeletedRequiresInternalSecretAndModelName(t *testing.T) {
	store := &deletionRouteStore{}
	o := Operations{Registry: NewRegistry(time.Minute), Store: store}
	const valid = `{"model_name":"fixture"}`
	if w := postModelDeleted(o, "ops", valid); w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	o.Secret = "ops"
	for _, tc := range []struct {
		key, body string
		code      int
	}{
		{"", valid, 401}, {"wrong", valid, 401}, {"ops", "{}", 422},
		{"ops", `{"model_name":null}`, 422}, {"ops", `{"model_name":9}`, 422},
		{"ops", valid + valid, 422}, {"ops", `{"model_name":"   "}`, 400},
	} {
		if w := postModelDeleted(o, tc.key, tc.body); w.Code != tc.code {
			t.Errorf("%s: %d %s", tc.body, w.Code, w.Body.String())
		}
	}
	if len(store.names) > 0 {
		t.Fatal("invalid request reached the store", store.names)
	}
}

func TestModelDeletedResolvesAffectedNodesAndModelNotices(t *testing.T) {
	const body = `{"model_name":" org/gone "}`
	store := &deletionRouteStore{configured: []int64{3, 7}, reset: []int64{3, 5, 9}}
	o := Operations{Registry: NewRegistry(time.Minute), Store: store, Secret: "ops"}
	var resolved []int64
	o.Registry.ResolveRemoteCode = func(_ context.Context, id int64, name string) {
		if name != "org/gone" {
			t.Errorf("unexpected model %q", name)
		}
		resolved = append(resolved, id)
	}
	check := func(nodes, notices []int64) {
		t.Helper()
		resolved = nil
		w := postModelDeleted(o, "ops", body)
		var result struct {
			Status string
			Nodes  []int64
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Status != "ok" || result.Nodes == nil || !slices.Equal(result.Nodes, nodes) || !slices.Equal(resolved, notices) {
			t.Fatal(w.Code, w.Body.String(), resolved)
		}
	}
	check([]int64{3, 7}, []int64{3, 5, 7, 9, 0})
	if !slices.Equal(store.names, []string{"org/gone"}) {
		t.Fatal(store.names)
	}
	store.configured, store.reset = nil, nil
	check(nil, []int64{0})
	resolved = nil
	store.err = errors.New("private database failure")
	if w := postModelDeleted(o, "ops", body); w.Code != 503 || strings.Contains(w.Body.String(), "private") || len(resolved) != 0 {
		t.Fatal(w.Code, w.Body.String(), resolved)
	}
	store.err = nil
	o.Registry.ResolveRemoteCode = nil
	check(nil, nil)
}
