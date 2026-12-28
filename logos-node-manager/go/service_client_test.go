package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceRequestAndRetryClassification(t *testing.T) {
	var count int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/logosdb/providers/logosnode/node-maintenance/cordon" {
			t.Errorf("path %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["shared_key"] != "fixture-key" || body["deployment_id"] != "order-1" {
			t.Errorf("unexpected maintenance request")
		}
		count++
		switch count {
		case 1:
			http.Error(w, `{"detail":"try again"}`, 503)
		case 2:
			fmt.Fprint(w, `{"status":"granted","online":true,"drained":true,"in_flight":{"worker":2,"orchestrator":1}}`)
		case 3:
			http.Error(w, `{"detail":"key refused"}`, 401)
		case 4:
			fmt.Fprint(w, `["foreign"]`)
		default:
			fmt.Fprint(w, `{"status":"unknown"}`)
		}
	}))
	defer server.Close()
	t.Setenv("NODE_MANAGER_KIND", "worker")
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", server.URL+"/")
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
	t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "0.001")
	c := change{t.TempDir(), Record{"id": "order-1"}}
	a, err := maintenance(t.Context(), "cordon", c, map[string]any{"shared_key": "ignored", "deployment_id": "ignored"})
	if err != nil || a["status"] != "granted" || count != 2 {
		t.Fatalf("cordon %v, %v", a, err)
	}
	for range 3 {
		_, err = maintenance(t.Context(), "cordon", c, nil)
		if err == nil || maintenanceRetryable(err) {
			t.Fatalf("expected permanent error, got %v", err)
		}
	}
	t.Setenv("NODE_MANAGER_KIND", "core")
	if maintenanceEnabled() {
		t.Fatal("core must not use a worker maintenance key")
	}
}

func TestOrdersDuplicateDeliveryAndReportAcknowledgement(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "deployments")
	acceptAck := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Path != "/api/deployments/deployer/report" {
			t.Error("wrong report URL or credential")
		}
		var b struct {
			Deployments   []map[string]any
			Kind, Version string
			Download      *downloadReport `json:"early_download"`
		}
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Kind != "worker" || b.Version != "0.1.0" {
			t.Errorf("wrong report %v", b)
		}
		if len(b.Deployments) != 2 {
			t.Errorf("expected valid and rejected records, got %v", b.Deployments)
		}
		if !acceptAck && b.Download == nil {
			t.Error("missing download state")
		}
		if acceptAck {
			fmt.Fprint(w, `{"acked":["ok","other"]}`)
		} else {
			fmt.Fprint(w, `{"acked":[]}`)
		}
	}))
	defer server.Close()
	l := &logosLink{kind: "worker", key: "fixture", directory: dir, endpoint: server.URL + "/api/deployments/deployer", sent: map[string]sentReport{}, wake: make(chan struct{}, 1)}
	valid := map[string]any{"id": "ok", "tag": "v1", "kind": "worker", "requested_by": "test"}
	l.accept(map[string]any{"orders": []any{valid}, "prefetch": map[string]any{"id": "prefetch", "tag": "v2"}})
	l.accept(map[string]any{"orders": []any{valid, map[string]any{"id": "other", "tag": "v2", "kind": "core"}}, "prefetch": map[string]any{"id": "prefetch", "tag": "v2"}})
	rows, err := listRecords(dir)
	if err != nil || len(rows) != 1 || rows[0]["from_logos"] != true || l.next == nil || l.known != "prefetch" {
		t.Fatal(rows, l.known, err)
	}
	l.download = &downloadReport{"prefetch", "downloaded", ""}
	rows[0]["phase"], rows[0]["outcome"], rows[0]["finished_at"] = "done", "succeeded", utcNow()
	if err = saveRecord(dir, rows[0]); err != nil {
		t.Fatal(err)
	}
	if err = l.report(t.Context()); err != nil || len(l.rejected) != 1 || l.download != nil {
		t.Fatal(err, l.rejected)
	}
	r, err := loadRecord(dir, "ok")
	if err != nil || r["reported_at"] != nil {
		t.Fatal(r, err)
	}
	acceptAck = true
	if err = l.report(t.Context()); err != nil || len(l.rejected) != 0 {
		t.Fatal(err)
	}
	r, err = loadRecord(dir, "ok")
	if err != nil || r["reported_at"] == nil {
		t.Fatal(r, err)
	}
	// Once acknowledged, no report request is due.
	if err = l.report(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPollUsesWorkerCredentialAndContextCancellation(t *testing.T) {
	polled := make(chan map[string]any, 1)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/deployments/deployer/poll" || r.Header.Get("Authorization") != "Bearer worker-key" {
			t.Error("unexpected poll")
		}
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		polled <- b
		<-r.Context().Done()
		close(done)
	}))
	defer server.Close()
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	t.Setenv("NODE_MANAGER_LOGOS_URL", server.URL)
	t.Setenv("NODE_MANAGER_DEPLOYER_KEY", "unused")
	t.Setenv("NODE_MANAGER_NODE_KEY", "worker-key")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := startLogosLink(ctx, engine{kind: "worker"})
	if l == nil {
		t.Fatal("missing link")
	}
	select {
	case b := <-polled:
		if b["known_prefetch"] != "" || b["wait_s"] != float64(25) || b["kind"] != "worker" {
			t.Fatal(b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no poll")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("orphaned long poll")
	}
}

func TestTerminalCLIReportsSurviveRestart(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "deployments")
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	t.Setenv("NODE_MANAGER_KIND", "worker")
	t.Setenv("NODE_MANAGER_NODE_KEY", "key")
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		if b["shared_key"] != "key" || !strings.HasSuffix(r.URL.Path, "/report") {
			t.Error("wrong maintenance report")
		}
		sent = append(sent, b["deployment_id"].(string))
		fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", server.URL)
	for _, id := range []string{"cli", "web"} {
		r := newRecord(dir, id, "v2", "human")
		r["phase"], r["outcome"], r["finished_at"], r["from_logos"] = "done", "succeeded", utcNow(), id == "web"
		if err := saveRecord(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	reportFinished(t.Context())
	reportFinished(t.Context())
	if len(sent) != 1 || sent[0] != "cli" {
		t.Fatal(sent)
	}
}
