package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestDaemonWorkerStartupMessages(t *testing.T) {
	for _, tc := range []struct{ name, drain, address, want, report string }{
		{"disabled", "false", "", "Draining is switched off", "the end of a deployment is not reported"},
		{"missing", "true", "", "Draining is enabled, but NODE_MANAGER_ORCHESTRATOR_URL or NODE_MANAGER_NODE_KEY is missing", "the end of a deployment is not reported"},
		{"enabled", "true", "https://fixture-name@control.invalid/path?fixture-token", "the node is cordoned at https://control.invalid", "reported to https://control.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOCKER_CONFIG", fakeDocker(t, "exit 1"))
			t.Setenv("NODE_MANAGER_LOGOS_URL", "")
			t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
			t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", tc.address)
			t.Setenv("NODE_MANAGER_DRAIN_ENABLED", tc.drain)
			t.Setenv("NODE_MANAGER_LOG_LEVEL", "info")
			t.Setenv("NODE_MANAGER_COMPOSE_FILE", "")
			t.Setenv("NODE_MANAGER_ENV_FILE", "")
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if code := serveDaemon(ctx); code != 0 {
				t.Fatal(code)
			}
			for _, want := range []string{"Node manager", "docker-compose.yml does not exist", tc.want, tc.report} {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("startup omitted %q", want)
				}
			}
			if strings.Contains(logs.String(), "fixture-") {
				t.Error("logged credentials or query values")
			}
		})
	}
}

func TestDaemonEarlyDownloadReports(t *testing.T) {
	for _, tc := range []struct{ name, pullError, state, message string }{
		{"success", "", "downloaded", ""},
		{"unknown manifest", "pulling\nmanifest unknown", "failed", "manifest unknown"},
		{"engine error", "", "failed", "docker compose: exit status 1: docker is gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerFixture(t)
			t.Setenv("PULL_ERROR", tc.pullError)
			link := &logosLink{kind: "worker", wake: make(chan struct{}, 1), next: &announcement{"plan", "v3"}}
			var start downloadReport
			previous := dockerCommand
			dockerCommand = func(args ...string) *exec.Cmd {
				if start.State == "" && link.download != nil {
					start = *link.download
				}
				if tc.name == "engine error" {
					return exec.Command("/bin/sh", "-c", "echo 'docker is gone' >&2; exit 1")
				}
				return previous(args...)
			}
			var logs bytes.Buffer
			prior := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(prior)
			attempted := link.prefetch(t.Context(), f.engine)
			dockerCommand = previous
			if !attempted || start != (downloadReport{"plan", "downloading", ""}) || link.download == nil || *link.download != (downloadReport{"plan", tc.state, tc.message}) {
				t.Errorf("download states: %v then %v", start, link.download)
			}
			if tc.name == "engine error" {
				if !strings.Contains(logs.String(), "early download of tag v3 failed") {
					t.Error("missing early download warning")
				}
				f.run(t, workerOrder("next", "v2"), "succeeded")
			}
		})
	}
}

func TestDaemonQueuedDeploymentPrecedesEarlyDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := offlineDaemon(t)
		t.Setenv("NODE_MANAGER_LOGOS_URL", "https://control.invalid")
		t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "")
		t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
		previous := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previous })
		http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			if strings.HasSuffix(req.URL.Path, "/poll") {
				return reportReply(200, `{"prefetch":{"id":"plan","tag":"v3"}}`)
			}
			return reportReply(200, "{}")
		})
		first := workerOrder("first", "v2")
		if err := first.save(); err != nil {
			t.Fatal(err)
		}
		stop := startDaemonLoop(t)
		time.Sleep(time.Second)
		stop()
		assertRecord(t, first.directory, "first", "succeeded", "")
		calls := f.read(t, "trace")
		up := strings.Index(calls, " up -d --no-deps worker|v2")
		if up < 0 || strings.Index(calls, " pull worker|v3") < up || strings.Count(calls, " pull worker|v3") != 1 {
			t.Fatal(calls)
		}
	})
}
