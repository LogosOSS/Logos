package main

import (
	"context"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A stop can leave the recovery marker behind after the original tag was
// restored. A saved order has its own Compose bundle and no longer needs
// the previous host file in that case.
func TestQueuedOrderAfterInterruptedPrefetchCleanup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		restored bool
	}{
		{"restored", true},
		{"removed", true},
		{"still pending", false},
		{"inspection failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := offlineDaemon(t)
				f.bundled(t, true)
				t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
				t.Setenv("NODE_MANAGER_LOGOS_URL", "https://control.invalid")
				t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "")
				var reports []string
				l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
					for _, item := range b["deployments"].([]any) {
						reports = append(reports, Record(item.(map[string]any)).stringValue("phase"))
					}
					return reportReply(200, `{"acked":["order"]}`)
				})
				transport := http.DefaultTransport
				http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/poll") {
						req.Body.Close()
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return transport.RoundTrip(req)
				})
				saveLinkRecord(t, l, "order", "queued")
				time.Sleep(time.Hour)
				original := "sha256:" + strings.Repeat("a", 64)
				if tc.name == "removed" || tc.name == "inspection failed" {
					original = ""
				}
				pulled := "sha256:" + strings.Repeat("b", 64)
				marker := prefetchRestore{Tag: "latest", Reference: "repo:latest", Previous: &original, Pulled: pulled}
				if err := marker.save(); err != nil {
					t.Fatal(err)
				}
				if tc.restored {
					f.put(t, "tags/latest", original)
				} else {
					f.put(t, "tags/latest", pulled)
				}
				deploymentCommand(t, func(args []string) *exec.Cmd {
					if tc.name == "inspection failed" && args[0] == "image" && args[len(args)-1] == "repo:latest" {
						return deploymentFailure("cannot contact the engine")
					}
					if args[0] == "compose" && slices.Contains(args, f.engine.file) {
						return deploymentFailure("old host compose file is no longer available")
					}
					return nil
				})
				stop := startDaemonLoop(t)
				time.Sleep(23 * time.Second)
				synctest.Wait()
				stop()
				r := linkRecord(t, l, "order")
				if !tc.restored {
					if r["phase"] != "queued" || !fileExists(prefetchMarker()) {
						t.Fatal("bypassed pending tag restoration")
					}
					f.check(t, "running", "old")
					return
				}
				if r["outcome"] != "succeeded" || r["reported_at"] == nil || fileExists(prefetchMarker()) {
					t.Fatalf("phase %v, reports %v, marker %t", r["phase"], reports, fileExists(prefetchMarker()))
				}
				f.check(t, "running", "new")
				f.check(t, "tags/latest", original)
			})
		})
	}
}
