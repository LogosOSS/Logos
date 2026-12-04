package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerHeartbeat(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), "heartbeat")
	now := time.Now().Truncate(time.Second)
	if err := workerHealth(stamp, now); err == nil {
		t.Fatal("missing heartbeat passed")
	}
	if err := os.WriteFile(stamp, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		age time.Duration
		ok  bool
	}{{-time.Second, false}, {0, true}, {29 * time.Second, true}, {30 * time.Second, false}} {
		mtime := now.Add(-test.age)
		if err := os.Chtimes(stamp, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		if got := workerHealth(stamp, now) == nil; got != test.ok {
			t.Errorf("age %s healthy %t, want %t", test.age, got, test.ok)
		}
	}
}

func TestAPIProbeRequiresOK(t *testing.T) {
	for _, status := range []int{200, 202, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/health" {
				t.Error("unexpected probe")
			}
			w.WriteHeader(status)
		}))
		if got := apiHealth(server.URL+"/health") == nil; got != (status == 200) {
			t.Errorf("status %d healthy %t", status, got)
		}
		server.Close()
	}
}
