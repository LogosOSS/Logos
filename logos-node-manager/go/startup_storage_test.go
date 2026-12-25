package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A full state directory can keep a restarted manager from writing its
// heartbeat while the previous deployment is still visible on disk.
func TestDaemonReportsPendingOrderWhileStartupIsBlocked(t *testing.T) {
	for _, recoverStorage := range []bool{false, true} {
		name := "shutdown"
		if recoverStorage {
			name = "recovery"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runBlockedStartup(t, recoverStorage)
			})
		})
	}
}

func runBlockedStartup(t *testing.T, recoverStorage bool) {
	t.Helper()
	f := offlineDaemon(t)
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
	t.Setenv("NODE_MANAGER_LOGOS_URL", "https://control.invalid")
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "")
	var reports, polls atomic.Int32
	var recovered atomic.Bool
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		if recovered.Load() {
			return reportReply(200, `{"acked":["pending","done"]}`)
		}
		items := b["deployments"].([]any)
		if len(items) != 1 {
			t.Errorf("unexpected pending deployment count: %d", len(items))
			return reportReply(500, "")
		}
		r := Record(items[0].(map[string]any))
		if r["id"] != "pending" || r["phase"] != "queued" || r["outcome"] != nil || !strings.Contains(r.stringValue("message"), "state directory") {
			t.Errorf("wrong status while storage is blocked: %v", r)
		}
		reports.Add(1)
		return reportReply(200, `{"acked":["pending"]}`)
	})
	saveLinkRecord(t, l, "pending", "queued")
	saveLinkRecord(t, l, "done", "done")
	cli := newRecord(l.directory, "z-cli", "v2", "test")
	if err := saveRecord(l.directory, cli); err != nil {
		t.Fatal(err)
	}
	// An existing directory blocks atomic publication even under a privileged test runner.
	path := filepath.Join(stateDirectory(), "heartbeat")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/poll") {
			req.Body.Close()
			polls.Add(1)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return transport.RoundTrip(req)
	})
	stop := startDaemonLoop(t)
	defer stop()
	time.Sleep(23 * time.Second)
	synctest.Wait()
	if heartbeatFresh(stateDirectory(), 30) {
		t.Error("a directory cannot stand in for the heartbeat file")
	}
	if reports.Load() != 2 || polls.Load() != 0 || f.read(t, "trace") != "" {
		t.Errorf("while blocked: status reports=%d polls=%d docker=%q", reports.Load(), polls.Load(), f.read(t, "trace"))
	}
	if r := linkRecord(t, l, "pending"); r["message"] != "" || r["phase"] != "queued" || r["started_at"] != nil {
		t.Errorf("changed saved state while blocked")
	}
	if linkRecord(t, l, "done")["reported_at"] != nil {
		t.Errorf("acknowledged a completed record on read-only storage")
	}
	if recoverStorage {
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		recovered.Store(true)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if polls.Load() == 0 || f.read(t, "trace") == "" {
			t.Errorf("daemon did not resume after storage recovered")
		}
		if r := linkRecord(t, l, "pending"); r["phase"] != "done" || r["outcome"] != "succeeded" {
			t.Errorf("saved order did not complete: %v/%v", r["phase"], r["outcome"])
		}
		f.check(t, "running", "new")
	}
}
