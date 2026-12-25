package main

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCommittedWorkerEventWakesOperatorStream(t *testing.T) {
	s := liveEventStore{notices: make(chan struct{})}
	api := setup(t, s, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	server := httptest.NewServer(api)
	defer server.Close()
	client := http.Client{Timeout: 1500 * time.Millisecond}
	response, err := client.Get(server.URL + "/sessions/7/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != ": keep-alive\n" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal(line, err)
	}
	body := fmt.Sprintf(`{"_request_id":%q,"_issued_at":%d,"session_id":7,"kind":"log","payload":{}}`, fixtureID, time.Now().Unix())
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("/worker/v1/store/add_event", body))
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	data, err := io.ReadAll(reader)
	if err != nil || !strings.Contains(string(data), `"text":"ready"`) || !strings.HasSuffix(string(data), "event: end\ndata: {}\n\n") {
		t.Fatal(string(data), err)
	}
	api.watchers.mu.Lock()
	defer api.watchers.mu.Unlock()
	if len(api.watchers.sessions) != 0 {
		t.Fatal("watcher survived a finished stream")
	}
}
