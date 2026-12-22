package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommittedClaimSurvivesHTTPDisconnect(t *testing.T) {
	d := workerReplayDatabase(t)
	if _, err := d.Exec("ALTER TABLE agent_worker_registry ADD COLUMN IF NOT EXISTS environment text, ADD COLUMN IF NOT EXISTS installation_id uuid"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO agent_worker_registry(worker_id,environment,installation_id,last_contact,ready)
		VALUES ($1,'test',$2,now(),true)`, fixtureWorker, fixtureID); err != nil {
		t.Fatal(err)
	}
	api := setup(t, d, "/unused")
	defer api.watchers.watch(1)()
	before := api.watchers.change(1)
	var dropped atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !dropped.Swap(true) {
			// Let the handler commit, then close the connection without sending its response.
			first := httptest.NewRecorder()
			api.ServeHTTP(first, r)
			if first.Code != http.StatusOK {
				t.Errorf("initial claim returned %d: %s", first.Code, first.Body)
			}
			panic(http.ErrAbortHandler)
		}
		api.ServeHTTP(w, r)
	}))
	defer server.Close()
	server.Client().Timeout = 5 * time.Second
	const path = "/worker/v1/store/claim_session"
	body := fmt.Sprintf(`{"_request_id":%q,"_issued_at":%d,"session_id":1,"max_active":1}`, fixtureID, time.Now().Unix())
	post := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = request(path, "").Header
		return server.Client().Do(req)
	}
	if res, err := post(); err == nil {
		res.Body.Close()
		t.Fatalf("lost response reached client with status %d", res.StatusCode)
	} else if !errors.Is(err, io.EOF) {
		t.Fatalf("expected a disconnect before response headers: %v", err)
	}
	after := api.watchers.change(1)
	var stored []byte
	err := d.QueryRow("SELECT result FROM agent_worker_receipts WHERE worker_id=$1 AND request_id=$2", fixtureWorker, fixtureID).Scan(&stored)
	if err != nil || before == after {
		t.Fatalf("first claim did not commit and notify: %v", err)
	}
	res, err := post()
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var want, got map[string]any
	if res.StatusCode != http.StatusOK || json.Unmarshal(stored, &want) != nil || json.NewDecoder(res.Body).Decode(&got) != nil ||
		got["status"] != "starting" || got["worker_id"] != fixtureWorker || !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed claim returned %d, got %v, want %v", res.StatusCode, got, want)
	}
	events, err := d.events(t.Context(), 1, 0, 2)
	if err != nil || len(events) != 1 || events[0].Kind != "log" || after != api.watchers.change(1) {
		t.Fatalf("expected one assignment and one notification: %v %v", events, err)
	}
}
