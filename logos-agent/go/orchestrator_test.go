package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCoreForwardsBoundCancellationAndSnapshot(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	var code atomic.Int64
	code.Store(200)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer core-secret" || r.Header.Get("X-Logos-Worker") != "" {
			t.Error("wrong credentials")
		}
		if c := code.Load(); c != 200 {
			http.Error(w, "fixture", int(c))
			return
		}
		switch r.URL.Path {
		case "/internal/client_tags/cancel":
			var payload map[string]string
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&payload) != nil || payload["tag"] != "agent:c784:6d5:4b7d:d644:c5d9:a329:43c1:fae6" {
				t.Error("wrong cancel tag", payload)
			}
			w.Write([]byte(`{"cancelled":2}`))
		case "/logosdb/scheduler_state":
			w.Write([]byte(`{"models":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("LOGOS_ORCHESTRATOR_URL", server.URL)
	run := func(path, body string, want int, fragment string) {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/"+path, body))
		if w.Code != want || !strings.Contains(w.Body.String(), fragment) {
			t.Fatal(path, w.Code, w.Body)
		}
	}
	run("model/cancel", `{"address":"172.22.0.8"}`, 200, `"cancelled":2`)
	run("model/cancel", `{"address":"unknown"}`, 400, "Invalid session address")
	run("model/cancel", `[]`, 422, "Invalid model")
	run("capacity/snapshot", `{}`, 200, `"models":[]`)
	code.Store(503)
	run("model/cancel", `{"address":"172.22.0.8"}`, 200, `"cancelled":null`)
	run("capacity/snapshot", `{}`, 503, "Scheduler snapshot unavailable")
	t.Setenv("LOGOS_AGENT_CAPACITY_TIMEOUT_S", "0.000000001")
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, request("/worker/v1/capacity/snapshot", `{}`))
	if recorder.Code != 503 || recorder.Header().Get("X-Logos-Worker-Error") != "capacity-timeout" {
		t.Fatal(recorder.Code, recorder.Header())
	}
	t.Setenv("LOGOS_INTERNAL_SECRET", "")
	run("capacity/snapshot", `{}`, 503, "Scheduler snapshot unavailable")
}
