package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentWorkerDeploymentIdentity(t *testing.T) {
	root := fakeDocker(t, "exit 1")
	t.Setenv("NODE_MANAGER_KIND", "agent_worker")
	t.Setenv("NODE_MANAGER_LOGOS_URL", "https://logos.invalid")
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "https://orchestrator.invalid")
	t.Setenv("NODE_MANAGER_DEPLOYER_KEY", "agent-deployer")
	t.Setenv("NODE_MANAGER_NODE_KEY", "gpu")
	t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "true")
	app, self := configuredEngine(false), configuredEngine(true)
	const own = "logos-agent-worker-deployer"
	if app.project != "logos-agent-worker" || self.project != own || self.service != own || self.container != own || self.file != filepath.Join(root, "docker-compose.deployer.yml") {
		t.Fatal(app, self)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // Inspect credentials without starting a poll.
	if link := startLogosLink(ctx, app); link == nil || link.key != "agent-deployer" || maintenanceEnabled() {
		t.Fatal("expected deployer credentials without GPU maintenance")
	}
}

func TestAgentWorkerRequiresBothBundles(t *testing.T) {
	fakeDocker(t, `
case "$1" in
 image) echo "$LABELS" ;;
 cp) if [ "$MISSING" = yes ]; then echo "Could not find the file in the container" >&2; exit 1; fi
     echo "services: {}" > "$3" ;;
esac`)
	t.Setenv("NODE_MANAGER_KIND", "agent_worker")
	for _, self := range []bool{false, true} {
		e := configuredEngine(self)
		name := "agent-worker.yaml"
		if self {
			name = "agent-worker-deployer.yml"
		}
		t.Setenv("LABELS", `{"io.logos.compose-bundle":"1"}`)
		t.Setenv("MISSING", "no")
		if path, _, err := e.fetchBundle(t.Context(), "run", "v2"); err != nil || filepath.Base(path) != name {
			t.Errorf("%s bundle: %s, %v", name, path, err)
		}
		t.Setenv("MISSING", "yes")
		if _, _, err := e.fetchBundle(t.Context(), "run", "v2"); err == nil || !strings.Contains(err.Error(), name+" could not be copied") {
			t.Errorf("%s copy failure: %v", name, err)
		}
		t.Setenv("LABELS", "{}")
		if _, _, err := e.fetchBundle(t.Context(), "run", "v2"); err == nil || !strings.Contains(err.Error(), "dedicated agent-worker compose bundle") {
			t.Errorf("%s missing label: %v", name, err)
		}
	}
}

func TestAgentWorkerMissingDigest(t *testing.T) {
	fakeDocker(t, `
case "$1" in
 pull) if [ "$RESULT" = fail ]; then echo "pull declined" >&2; exit 1; fi ;;
 image) echo "$RESULT" ;;
esac`)
	for _, result := range []string{"fail", "[]", `["other/repo@sha256:abc"]`} {
		t.Setenv("RESULT", result)
		if digest, err := releaseDigest(t.Context(), "registry.example/logos-agent", "build"); digest != "" || err == nil || !strings.Contains(err.Error(), "could not") {
			t.Errorf("result %s: digest %q, err %v", result, digest, err)
		}
	}
}

func agentOrder(t *testing.T, phase string) (engine, change) {
	t.Helper()
	t.Setenv("NODE_MANAGER_KIND", "agent_worker")
	e := configuredEngine(false)
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "run", "release", "test")}
	c.Record["phase"], c.Record["compose_settled"] = phase, true
	c.Record["agent_image_env"] = map[string]string{"REGISTRY": "registry.example", "LOGOS_AGENT_IMAGE_SHA256": "one", "LOGOS_AGENT_WORKSPACE_IMAGE_SHA256": "two"}
	e.loadPins(c)
	return e, c
}

func TestAgentWorkerSelfUpdateOptOut(t *testing.T) {
	fakeDocker(t, "exit 1")
	e, c := agentOrder(t, "done")
	c.Record["outcome"] = "succeeded"
	if err := os.WriteFile(e.envFile, []byte("NODE_MANAGER_SELF_UPDATE=false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := enqueueSelfUpdate(c, e); err != nil {
		t.Fatal(err)
	}
	if next, err := loadRecord(filepath.Join(stateDirectory(), "self-update"), "run"); err != nil || next != nil {
		t.Fatalf("opted out, got %v, %v", next, err)
	}
}

const agentStatusCommands = `
case "$*" in
 'compose '*' config --services') echo 'agent-worker workspace-image logos-agent-gateway logos-agent-remote-gateway logos-agent-egress-proxy' ;;
 'ps '*) echo 'a b c d e' ;;
 'inspect '*) cat "$NODE_MANAGER_PROJECT_DIR/infos" ;;
 'compose '*' logs '*) echo "$*" ;;
 *) exit 2 ;;
esac`

func writeAgentStatus(t *testing.T, name string, items []containerInfo) {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("NODE_MANAGER_PROJECT_DIR"), name), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAgentWorkerFailedServiceLogs(t *testing.T) {
	for _, tc := range []struct {
		name, svc string
		change    func(*containerInfo)
	}{
		{"old runner", "agent-worker", func(c *containerInfo) { c.Config.Image = "old" }},
		{"no health check", "logos-agent-gateway", func(c *containerInfo) { c.State.Health.Status = "" }},
		{"failed init", "workspace-image", func(c *containerInfo) { c.State.ExitCode = 2 }},
		{"unfinished init", "workspace-image", func(c *containerInfo) { c.State.Running = true; c.State.Status = "running" }},
		{"old workspace", "workspace-image", func(c *containerInfo) { c.Config.Image = "old" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, agentStatusCommands)
			t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", "0.000001")
			e, c := agentOrder(t, "verifying")
			items := healthyAgentContainers(e.expectedAgentImages())
			for i := range items {
				if items[i].ID == tc.svc {
					tc.change(&items[i])
				}
			}
			writeAgentStatus(t, "infos", items)
			if err := e.deploy(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			if c.stringValue("outcome") != "failed" || !strings.Contains(c.stringValue("message"), tc.svc) || !strings.HasSuffix(c.stringValue("failure_logs"), " --tail 30 "+tc.svc) {
				t.Fatal(c.Record)
			}
		})
	}
}

func TestAgentWorkerPartialStartAndRecovery(t *testing.T) {
	fakeDocker(t, `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$*" in
 'ps '*) if [ ! -f started ]; then exit 0; fi ;;
 'compose '*' pull') exit 0 ;;
 'compose '*' config --format json') echo '{"services":{}}'; exit 0 ;;
 'compose '*' up '*)
   if [ ! -f started ]; then touch started; echo "dependency is unhealthy" >&2; exit 1; fi
   exit 0 ;;
 'inspect '*) if [ -f warming ]; then cat warming; rm warming; exit 0; fi ;;
esac
`+agentStatusCommands)
	t.Setenv("NODE_MANAGER_SWAP_TIMEOUT_S", "10")
	t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", "10")
	e, c := agentOrder(t, "queued")
	items := healthyAgentContainers(e.expectedAgentImages())
	writeAgentStatus(t, "infos", items)
	for i := range items {
		if items[i].ID == "agent-worker" {
			items[i].RestartCount = 1
			items[i].State.Health.Status = "unhealthy"
		}
	}
	writeAgentStatus(t, "warming", items)
	if err := e.deploy(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(os.Getenv("TRACE"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(raw)
	events, err := json.Marshal(c.Record["events"])
	if err != nil {
		t.Fatal(err)
	}
	if c.stringValue("outcome") != "succeeded" || !strings.Contains(string(events), "waiting for services: agent-worker") || !strings.Contains(string(events), `"phase":"verifying"`) {
		t.Fatal(c.Record)
	}
	pull, bind, up := strings.Index(calls, " pull|release"), strings.Index(calls, " config --format json|release"), strings.Index(calls, " up ")
	if pull < 0 || bind <= pull || up <= bind || strings.Count(calls, " up -d --remove-orphans|release") != 2 || strings.Count(calls, " up ") != 2 {
		t.Fatal(calls)
	}
	next, err := loadRecord(filepath.Join(stateDirectory(), "self-update"), "run")
	if err != nil || next.stringValue("tag") != "release" {
		t.Fatal(next, err)
	}
}

func TestAgentWorkerStartFailureNeverRollsBack(t *testing.T) {
	fakeDocker(t, `
case "$*" in
 'ps '*) echo old ;;
 'inspect '*) echo '[{"Id":"old","Image":"oldimage","Config":{"Image":"runner:before"}}]' ;;
 'compose '*' pull') ;;
 'compose '*' config --format json') echo '{"services":{}}' ;;
 'compose '*' up '*) echo 'port is already allocated' >&2; exit 1 ;;
 *) exit 2 ;;
esac`)
	t.Setenv("NODE_MANAGER_SWAP_TIMEOUT_S", "0.05")
	e, c := agentOrder(t, "queued")
	if err := e.deploy(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	trace, err := os.ReadFile(os.Getenv("TRACE"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(trace)
	if c.stringValue("outcome") != "failed" || c.stringValue("failure") != "swap_failed" || c.Record["rollback_images_kept"] == true {
		t.Fatal(c.Record)
	}
	if strings.Contains(calls, "tag ") || strings.Contains(calls, rollbackTag) || !strings.Contains(calls, " up ") || strings.Count(calls, " up ") != strings.Count(calls, " up -d --remove-orphans|release") {
		t.Fatalf("%v\n%s", c.Record, calls)
	}
}
