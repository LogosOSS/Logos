package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func projectService(service, id, health string) containerInfo {
	c := containerInfo{ID: id}
	c.State.Status = "running"
	c.State.Running = true
	c.State.Health.Status = health
	c.Config.Labels = map[string]string{serviceLabel: service}
	return c
}

func TestCoreDeploymentChecksAllReplicasAndPublicAPI(t *testing.T) {
	for _, scenario := range []string{"succeeded", "unchanged", "replicas", "restarted", "missing-api", "invalid-base-url"} {
		t.Run(scenario, func(t *testing.T) {
			root := fakeDocker(t, `
case "$*" in
    'ps '*) echo ids ;;
    'inspect '*) cat "$NODE_MANAGER_PROJECT_DIR/current" ;;
    *'config --format json') echo '{"services":{}}' ;;
    *'config --services') printf '%s\n' logos-webservice logos-gateway logos-agent ;;
    *' up '*) cp "$NODE_MANAGER_PROJECT_DIR/next" "$NODE_MANAGER_PROJECT_DIR/current" ;;
    *'logs --no-color'*) echo incident ;;
esac`)
			t.Setenv("NODE_MANAGER_KIND", "core")
			t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", ".04")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/info" || scenario == "missing-api" {
					w.WriteHeader(503)
					return
				}
				fmt.Fprint(w, "{}")
			}))
			defer srv.Close()
			if scenario == "invalid-base-url" {
				t.Setenv("NODE_MANAGER_LOGOS_URL", "invalid://fixture.invalid")
				t.Setenv("NODE_MANAGER_DEPLOYER_KEY", "fixture")
				t.Setenv("NODE_MANAGER_CORE_HEALTH_URL", "")
			} else {
				t.Setenv("NODE_MANAGER_CORE_HEALTH_URL", srv.URL+"/api/info")
			}
			os.WriteFile(filepath.Join(root, ".env"), []byte("LOGOS_WEBSERVICE_REPLICAS=2\nLOGOS_GATEWAY_REPLICAS=2\n"), 0600)
			items := []containerInfo{projectService("logos-webservice", "web1", "healthy"), projectService("logos-webservice", "web2", "healthy"), projectService("logos-gateway", "gw1", ""), projectService("logos-gateway", "gw2", ""), projectService("logos-agent", "agent", "healthy")}
			items[4].Config.Env = []string{"LOGOS_AGENT_WORKSPACE_IMAGE=reg/ws:release"}
			first, _ := json.Marshal(items)
			os.WriteFile(filepath.Join(root, "current"), first, 0600)
			if scenario != "unchanged" {
				items[4].ID = "replaced"
			}
			switch scenario {
			case "restarted":
				items[4].RestartCount = 1
			case "replicas":
				items = items[1:]
			}
			next, _ := json.Marshal(items)
			os.WriteFile(filepath.Join(root, "next"), next, 0600)
			dir := filepath.Join(stateDirectory(), "deployments")
			order := change{dir, newRecord(dir, "r", "tag", "test")}
			e := configuredEngine(false)
			if err := e.deploy(context.Background(), order); err != nil {
				t.Fatal(err)
			}
			saved, err := loadRecord(dir, "r")
			if err != nil {
				t.Fatal(err)
			}
			trace, _ := os.ReadFile(filepath.Join(root, "trace"))
			if !strings.Contains(string(trace), "--scale logos-webservice=2") {
				t.Fatalf("missing scale: %s", trace)
			}
			switch scenario {
			case "invalid-base-url":
				if status := saved.stringValue("outcome"); status != "succeeded" {
					t.Fatalf("invalid optional base URL blocked healthy deployment: %s", status)
				}
			case "succeeded", "unchanged":
				if saved.stringValue("outcome") != scenario {
					t.Fatal(saved)
				}
				cleaned := strings.Contains(string(trace), "image prune -af") && strings.Contains(string(trace), "pull reg/ws:release")
				if cleaned != (scenario == "succeeded") {
					t.Fatalf("unexpected cleanup: %s", trace)
				}
			default:
				if saved.stringValue("failure") != "verify_failed" || saved.stringValue("outcome") != "failed" {
					t.Fatal(saved)
				}
				if scenario != "missing-api" && saved.stringValue("failure_logs") != "incident" {
					t.Fatal("missing service logs", saved)
				}
				if strings.Contains(string(trace), "image prune") || strings.Contains(string(trace), "--force-recreate") {
					t.Fatalf("invalid cleanup or rollback: %s", trace)
				}
			}
		})
	}
}

func TestRepeatedInternalErrorsChooseRecoveryFromSavedPhase(t *testing.T) {
	fakeDocker(t, "echo logs")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := filepath.Join(stateDirectory(), "deployments")
	for _, tc := range []struct{ id, phase, want, outcome string }{
		{"retry", "queued", "queued", ""}, {"swap", "swapping", "rolling_back", ""}, {"verify", "verifying", "rolling_back", ""},
		{"rollback", "rolling_back", "done", "failed"}, {"setup", "pulling", "done", "failed"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			c := change{dir, newRecord(dir, tc.id, "v", "test")}
			c.Record["phase"] = tc.phase
			c.Record["attempts"] = 2
			c.Record["previous_image_id"] = "old"
			if tc.id == "retry" {
				c.Record["attempts"] = 0
			}
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			recordError(ctx, c, configuredEngine(false), errors.New("inspect temporarily unavailable"))
			r, err := loadRecord(dir, tc.id)
			if err != nil || r.stringValue("phase") != tc.want || r.stringValue("outcome") != tc.outcome {
				t.Fatal(err, r)
			}
			if tc.phase == "rolling_back" && r.stringValue("failure") != "rollback_failed" {
				t.Fatal(r)
			}
			if tc.id == "retry" && r["attempts"] != float64(1) {
				t.Fatal(r)
			}
		})
	}
}

func TestDockerCancellationDeliversTerminateBeforeForcedKill(t *testing.T) {
	root := fakeDocker(t, `set +e
trap 'echo terminated > "$NODE_MANAGER_PROJECT_DIR/signal"; exit 0' TERM
touch "$NODE_MANAGER_PROJECT_DIR/started"
while :; do sleep 0.1; done`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := docker(ctx, 5*time.Second, nil, "compose"); done <- err }()
	until := time.Now().Add(3 * time.Second)
	for !fileExists(filepath.Join(root, "started")) {
		if time.Now().After(until) {
			t.Fatal("fixture did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(root, "signal")); err != nil || !strings.Contains(string(raw), "terminated") {
		t.Fatal(string(raw), err)
	}
}
