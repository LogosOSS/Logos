package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWorkerOperatorRoundTrip(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	result := make(chan workerReply, 1)
	go func() {
		answer, err := api.commands.call(t.Context(), fixtureWorker, "messages", map[string]any{"session_id": 7})
		if err != nil {
			t.Error(err)
		}
		result <- answer
	}()
	deadline := time.Now().Add(time.Second)
	for {
		api.commands.mu.Lock()
		queued := len(api.commands.pending)
		api.commands.mu.Unlock()
		if queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command was not queued")
		}
		time.Sleep(time.Millisecond)
	}
	heartbeat := func(ready bool) []workerCommand {
		t.Helper()
		payload := `{"ready":false,"resources":{"max_parallel":2,"session_memory_mb":128,"budget_mb":512}}`
		if ready {
			payload = strings.Replace(payload, "false", "true", 1)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/heartbeat", payload))
		var reply struct {
			LastContact time.Time       `json:"last_contact"`
			Commands    []workerCommand `json:"commands"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.LastContact.IsZero() {
			t.Fatalf("heartbeat: %d %s", w.Code, w.Body)
		}
		return reply.Commands
	}
	if commands := heartbeat(false); len(commands) != 0 {
		t.Fatal("unready worker was assigned work")
	}
	commands := heartbeat(true)
	if len(commands) != 1 || commands[0].Operation != "messages" {
		t.Fatalf("missing operator command: %+v", commands)
	}
	if more := heartbeat(true); len(more) != 0 {
		t.Fatal("duplicate operator command")
	}
	path := "/worker/v1/replies/" + commands[0].ID + "?code=200"
	oversized := httptest.NewRecorder()
	api.ServeHTTP(oversized, request(path, strings.Repeat("x", 512*1024+1)))
	if oversized.Code != 413 {
		t.Fatalf("oversized reply accepted: %d", oversized.Code)
	}
	out := httptest.NewRecorder()
	api.ServeHTTP(out, request(path, "result"))
	if out.Code != 200 {
		t.Fatal(out.Body)
	}
	if reply := <-result; reply.status != 200 || string(reply.data) != "result" {
		t.Fatalf("unexpected operator result: %+v", reply)
	}
	out = httptest.NewRecorder()
	api.ServeHTTP(out, request(path, "again"))
	if out.Code != 404 {
		t.Fatal("duplicate reply accepted")
	}
}

func TestOperatorCancellationAndQueueLimit(t *testing.T) {
	q := workerCommands{pending: make(map[string]*pendingCommand)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.call(ctx, "worker", "storage", nil); err == nil || len(q.pending) != 0 {
		t.Fatal("cancelled operator request retained")
	}
	for i := range 64 {
		q.pending[string(rune('a'+i))] = &pendingCommand{}
	}
	if _, err := q.call(t.Context(), "worker", "storage", nil); err == nil {
		t.Fatal("operator queue exceeded limit")
	}
}

func TestHeartbeatRequiresCompleteResources(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	for _, input := range []string{
		`{}`, `{"ready":true,"resources":{}}`,
		`{"ready":true,"resources":{"max_parallel":-1,"session_memory_mb":1,"budget_mb":32}}`,
		`{"ready":true,"resources":{"max_parallel":1,"session_memory_mb":0,"budget_mb":32}}`,
		`{"ready":true,"resources":{"max_parallel":1,"session_memory_mb":1,"budget_mb":32,"host_mb":0}}`,
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/heartbeat", input))
		if w.Code != 422 {
			t.Fatalf("invalid heartbeat accepted %q: %s", input, w.Body)
		}
	}
	for _, failure := range []error{errDifferentWorker, errLocalJobs, errors.New("db down")} {
		api.store = fixtureStore{failure}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/heartbeat", `{"ready":true,"resources":{"max_parallel":0,"session_memory_mb":1,"budget_mb":0}}`))
		expected := 409
		if failure != errDifferentWorker && failure != errLocalJobs {
			expected = 500
		}
		if w.Code != expected {
			t.Fatalf("heartbeat %s: got %d", failure, w.Code)
		}
	}
}
