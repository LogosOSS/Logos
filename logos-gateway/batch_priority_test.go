package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"testing"

	"logos.local/gateway/credentials"
)

func TestLocalHandoffReplacesClientBatchPriority(t *testing.T) {
	const signed = "2b006ed84791cc9fcdd825d1f2843fbea4bc403c79956081f4e32d35836629f2"
	for _, tc := range []struct {
		name         string
		queued       bool
		secret, want string
	}{
		{"interactive", false, "fixture", ""},
		{"batch", true, "fixture", signed},
		{"disabled", true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOGOS_INTERNAL_SECRET", tc.secret)
			proxy, err := orchestratorProxy("http://scheduler.test")
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			r.Header.Set(credentials.BatchPriorityHeader, "client")
			r.Header.Add(credentials.BatchPriorityHeader, signed)
			if tc.queued {
				r = r.WithContext(context.WithValue(r.Context(), batchPriorityKey{}, 501))
			}
			out := r.Clone(r.Context())
			proxy.Rewrite(&httputil.ProxyRequest{In: r, Out: out})
			if values := out.Header.Values(credentials.BatchPriorityHeader); out.Header.Get(credentials.BatchPriorityHeader) != tc.want || len(values) > 1 {
				t.Fatal("unexpected batch priority on local handoff")
			}
		})
	}
}
