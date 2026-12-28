package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Each up installs a complete inspection snapshot. For a service that is
// still starting, the next inspect makes a second snapshot visible.
const coreReleaseCommands = `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$*" in
 'ps '*) echo ids ;;
 'inspect '*) cat current; if test -f late && test -f started; then mv late current; fi ;;
 'tag '*) if test "$FAULT" = retention; then echo 'no space left on device' >&2; exit 1; fi ;;
 'image inspect '*'Config.Labels'*) echo '{"io.logos.compose-bundle":"1"}' ;;
 'image inspect '*) echo saved ;;
 'create --pull never --network none '*) echo 'bind source path does not exist' >&2; exit 1 ;;
 'pull '*|create\ *|rm\ *) ;;
 'cp '*) cp bundle "$3" ;;
 *'config -q') ;;
 *'config --format json')
    if test "$FAULT" = config; then echo 'variable is not set' >&2; exit 1; fi
    if test "$FAULT" = bind; then
      echo '{"services":{"logos-agent":{"image":"app:v2","volumes":[{"type":"bind","source":"/required","bind":{"create_host_path":false}}]}}}'
    else echo '{"services":{}}'; fi ;;
 *'config --services') echo "$SERVICES" ;;
 *'config --images') echo "repo:$IMAGE_TAG" ;;
 *' pull') if test "$FAULT" = pull; then echo 'denied: unauthorized' >&2; exit 1; fi ;;
 *' up '*)
    case "$IMAGE_TAG" in
      v1|node-manager-rollback)
         if test "$FAULT" = rollback; then echo 'no such image' >&2; exit 1; fi
         cp before current ;;
      *)
         case "$FAULT" in
           start|retention|rollback) echo 'port is already allocated' >&2; exit 1 ;;
         esac
         cp next current; touch started ;;
    esac ;;
 *'logs --no-color'*) echo 'service log line' ;;
 'image prune '*) if test "$FAULT" = prune; then echo 'prune refused' >&2; exit 1; fi ;;
 *) exit 2 ;;
esac`

const coreNames = "logos-orchestrator logos-webservice logos-db"

func coreReplicas(version string) []containerInfo {
	items := []containerInfo{projectService("logos-orchestrator", version+"-orch", ""), projectService("logos-webservice", version+"-web", ""), projectService("logos-db", "old-db", "healthy")}
	items[2].RestartCount = 3
	for i := range items {
		items[i].Image = "image-" + items[i].ID
		items[i].Config.Image = "reg/" + items[i].Config.Labels[serviceLabel] + ":v1"
	}
	return items
}

func coreSnapshot(t *testing.T, f workerFixture, name string, items []containerInfo) {
	t.Helper()
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, name, string(data))
}

func newCoreRelease(t *testing.T, fault string) workerFixture {
	t.Helper()
	resetManagerLayout(t)
	root := fakeDocker(t, coreReleaseCommands)
	t.Setenv("SERVICES", coreNames)
	t.Setenv("FAULT", fault)
	t.Setenv("NODE_MANAGER_KIND", "core")
	for _, key := range []string{"DEPLOYER_KEY", "CORE_HEALTH_URL", "SCALE_SERVICE", "REPLICAS_VARIABLE"} {
		t.Setenv("NODE_MANAGER_"+key, "")
	}
	t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", "60")
	t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "30")
	f := workerFixture{root, configuredEngine(false)}
	coreSnapshot(t, f, "before", coreReplicas("old"))
	coreSnapshot(t, f, "current", coreReplicas("old"))
	coreSnapshot(t, f, "next", coreReplicas("new"))
	return f
}

func TestCoreDeploymentSequence(t *testing.T) {
	for _, mode := range []string{"success", "unchanged", "scale", "workspace", "relay", "prune", "restart"} {
		t.Run(mode, func(t *testing.T) {
			f := newCoreRelease(t, mode)
			c := workerOrder("order", "v2")
			next := coreReplicas("new")
			outcome, message, scale := "succeeded", "now running tag v2", "1"
			switch mode {
			case "unchanged":
				next = coreReplicas("old")
				outcome, message = "unchanged", "every service already runs this version"
			case "scale":
				f.put(t, ".env", "LOGOS_WEBSERVICE_REPLICAS=2\n")
				next = append(next, projectService("logos-webservice", "other-web", "healthy"))
				scale = "2"
			case "workspace", "relay":
				f.put(t, ".env", "COMPOSE_PROFILES=agent\n")
				agent := projectService("logos-agent", "relay", "healthy")
				if mode == "workspace" {
					agent.Config.Env = []string{"LOGOS_AGENT_WORKSPACE_IMAGE=reg/workspace:v2"}
				}
				next = append(next, agent)
			case "restart":
				if err := f.engine.deployPhase(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				coreSnapshot(t, f, "current", next)
				if err := c.advance("swapping", ""); err != nil {
					t.Fatal(err)
				}
				c.Record = savedDrain(t, c)
				if err := f.engine.deployPhase(t.Context(), c); err != nil || c.Record["phase"] != "verifying" {
					t.Fatal(c.Record, err)
				}
			}
			coreSnapshot(t, f, "next", next)
			r := f.run(t, c, outcome)
			if r["phase"] != "done" || r["message"] != message || r["previous_tag"] != "v1" || r["rollback_images_kept"] != true {
				t.Fatal(r)
			}
			if !slices.Equal(previousIDs(change{c.directory, r}), []string{"old-orch", "old-web", "old-db"}) || !strings.HasPrefix(releaseNotes(r), "3 of 3 container(s) run now; deploying tag v2") {
				t.Error(r["events"], r["previous_container_ids"])
			}
			calls := f.read(t, "trace")
			if mode != "restart" {
				keep, pull, bind, up := strings.Index(calls, "tag image-old-orch"), strings.Index(calls, " pull|v2"), strings.Index(calls, " config --format json|v2"), strings.Index(calls, " up ")
				if keep < 0 || keep >= pull || pull >= bind || bind >= up {
					t.Fatal(calls)
				}
			}
			if !strings.Contains(calls, "--scale logos-webservice="+scale+"|v2") || !strings.Contains(calls, "config --services") {
				t.Fatal(calls)
			}
			prune, workspace := strings.Index(calls, "image prune"), strings.Index(calls, "pull reg/workspace:v2")
			if (prune >= 0) != (outcome == "succeeded") || (workspace >= 0) != (mode == "workspace") || workspace >= 0 && workspace <= prune {
				t.Error(calls)
			}
		})
	}
}

func TestCoreDeploymentChecks(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, failure, fragment, logs string
		duration                               time.Duration
	}{
		{"gateway", "rolled_back", "verify_failed", "logos-gateway runs 1 of 2 ready copies", "logos-gateway", 60 * time.Second},
		{"missing", "rolled_back", "verify_failed", "not ready after 60 s: logos-webservice runs 0 of 1 ready copy", "logos-webservice", 60 * time.Second},
		{"old unhealthy", "rolled_back", "verify_failed", "logos-db runs 0 of 1 ready copy", "logos-db", 60 * time.Second},
		{"old recovers", "succeeded", "", "logos-db runs 0 of 1 ready copy", "", 30 * time.Second},
		{"late", "succeeded", "", "logos-webservice runs 0 of 1 ready copy", "", 30 * time.Second},
		{"restarts", "rolled_back", "verify_failed", "logos-webservice restarted 2 time(s)", "logos-webservice", 0},
		{"unhealthy", "rolled_back", "verify_failed", "unhealthy", "logos-orchestrator", 0},
		{"multiple", "rolled_back", "verify_failed", "logos-orchestrator exited with code 7", "logos-orchestrator logos-webservice", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCoreRelease(t, "")
				next := coreReplicas("new")
				switch tc.name {
				case "gateway":
					t.Setenv("SERVICES", coreNames+" logos-gateway")
					f.put(t, ".env", "LOGOS_GATEWAY_REPLICAS=2\n")
					before := append(coreReplicas("old"), projectService("logos-gateway", "old-gw", ""), projectService("logos-gateway", "other-gw", ""))
					coreSnapshot(t, f, "current", before)
					coreSnapshot(t, f, "before", before)
					next = append(next, projectService("logos-gateway", "new-gw", ""))
				case "missing", "late":
					next = []containerInfo{next[0], next[2]}
				case "old unhealthy", "old recovers":
					next[2].State.Health.Status = "unhealthy"
				case "restarts":
					next[1].RestartCount = 2
				case "unhealthy":
					next[0].State.Health.Status = "unhealthy"
				case "multiple":
					next[0].State.Status, next[0].State.Running, next[0].State.ExitCode = "exited", false, 7
					next[1].RestartCount = 2
					next = append(next, projectService("logos-webservice", "second-web", "unhealthy"))
				}
				if tc.name == "late" || tc.name == "old recovers" {
					coreSnapshot(t, f, "late", coreReplicas("new"))
				}
				coreSnapshot(t, f, "next", next)
				start := time.Now()
				r := f.run(t, workerOrder("order", "v2"), tc.outcome)
				if r.stringValue("failure") != tc.failure || time.Since(start) != tc.duration {
					t.Fatal(r, time.Since(start))
				}
				message := r.stringValue("message")
				if tc.failure == "" {
					message = releaseNotes(r)
				} else if !strings.HasSuffix(message, "Rolled back to tag v1.") {
					t.Error(message)
				}
				if !strings.Contains(message, tc.fragment) {
					t.Errorf("want %q in %q", tc.fragment, message)
				}
				trace := f.read(t, "trace")
				if tc.logs != "" {
					if r["failure_logs"] != "service log line" || !strings.Contains(trace, "logs --no-color --tail 30 "+tc.logs+"|") || strings.Contains(trace, "image prune") {
						t.Error("wrong service logs or cleanup", trace)
					}
				} else if strings.Contains(trace, "logs --no-color") {
					t.Error(trace)
				}
			})
		})
	}
}

func TestCoreHealthProbeDuringRollback(t *testing.T) {
	for _, mode := range []string{"disabled", "unavailable", "unchanged", "sensitive URL", "invalid URL"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCoreRelease(t, "")
				url := "https://control.invalid/api/info"
				if mode == "sensitive URL" {
					url = "https://example:hidden@control.invalid/api/info?secret=hidden#hidden"
				}
				if mode == "invalid URL" {
					url = "https://[broken.invalid/?hidden"
				}
				outcome := "failed"
				if mode == "disabled" {
					outcome = "succeeded"
				} else {
					t.Setenv("NODE_MANAGER_CORE_HEALTH_URL", url)
				}
				if mode == "unchanged" {
					coreSnapshot(t, f, "next", coreReplicas("old"))
				}
				prev := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = prev })
				calls := 0
				http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.URL.Path != "/api/info" || req.URL.Host != "control.invalid" || req.Method != "GET" {
						t.Fatal("unexpected health probe")
					}
					return reportReply(503, "")
				})
				r := f.run(t, workerOrder("order", "v2"), outcome)
				if mode == "disabled" {
					if calls != 0 {
						t.Fatal(calls)
					}
					return
				}
				expectedCalls := 6
				if mode == "invalid URL" {
					expectedCalls = 0
				}
				if calls != expectedCalls || r["failure"] != "rollback_failed" || !strings.Contains(r.stringValue("message"), "does not answer yet") {
					t.Error(r["message"], calls)
				}
				if mode == "unavailable" && !strings.Contains(r.stringValue("message"), url) {
					t.Error(r["message"])
				}
				if strings.Contains(r.stringValue("message")+releaseNotes(r), "hidden") || strings.Contains(f.read(t, "trace"), "logs --no-color") {
					t.Fatal("health check leaked URL data or requested service logs")
				}
			})
		})
	}
}

func TestCoreInterruptedBeforeStart(t *testing.T) {
	f := newCoreRelease(t, "")
	c := workerOrder("order", "v2")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := f.engine.deploy(ctx, c); !errors.Is(err, context.Canceled) || c.Record["phase"] != "queued" || f.read(t, "trace") != "" {
		t.Fatal(err, c.Record)
	}
}

func TestCoreDeploymentFailures(t *testing.T) {
	for _, tc := range []struct {
		fault, outcome, failure, fragment string
		starts                            int
	}{
		{"pull", "failed", "pull_failed", "denied: unauthorized", 0},
		{"bind", "failed", "pull_failed", "tag v2 mounts paths that do not exist on this host: logos-agent: /required", 0},
		{"config", "failed", "pull_failed", "could not be checked: docker compose config failed", 0},
		{"start", "rolled_back", "swap_failed", "docker compose up failed: port is already allocated. Rolled back to tag v1.", 2},
		{"retention", "failed", "swap_failed", "The core could not roll back automatically", 1},
		{"rollback", "failed", "rollback_failed", "docker compose up failed: port is already allocated. The rollback failed too: docker compose up failed: no such image", 2},
		{"missing services", "failed", "rollback_failed", "The rollback failed too: not ready after 60 s", 2},
		{"unknown tag", "rolled_back", "swap_failed", "Rolled back to the version that ran before.", 2},
		{"no history", "failed", "swap_failed", "The core could not roll back automatically", 1},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCoreRelease(t, tc.fault)
				switch tc.fault {
				case "unknown tag":
					items := coreReplicas("old")
					for i := range items {
						items[i].Config.Image = "reg/" + items[i].Config.Labels[serviceLabel]
					}
					coreSnapshot(t, f, "current", items)
					t.Setenv("FAULT", "start")
				case "missing services":
					coreSnapshot(t, f, "before", coreReplicas("old")[2:])
					t.Setenv("FAULT", "start")
				case "no history":
					f.bundled(t, true)
					f.put(t, "bundle", "services: {}")
					t.Setenv("FAULT", "start")
				}
				r := f.run(t, workerOrder("order", "v2"), tc.outcome)
				msg := r.stringValue("message")
				if tc.fault == "start" && msg != tc.fragment {
					t.Error(msg)
				}
				if r.stringValue("failure") != tc.failure || !strings.Contains(msg, tc.fragment) {
					t.Errorf("want %s with %q, got %v %q", tc.failure, tc.fragment, r["failure"], msg)
				}
				calls := f.read(t, "trace")
				if strings.Contains(calls, "image prune") || strings.Contains(calls, "pull reg/workspace:") || strings.Count(calls, " up ") != tc.starts {
					t.Error(calls)
				}
				if tc.fault == "bind" && !strings.Contains(calls, "config --format json|v2") {
					t.Error(calls)
				}
				if tc.starts == 0 && !strings.Contains(msg, "were not touched") {
					t.Error(msg)
				}
				if tc.fault == "retention" && !strings.Contains(releaseNotes(r), "no space left on device") {
					t.Error(r["events"])
				}
				if tc.fault == "no history" && !strings.Contains(releaseNotes(r), "the compose file that ran is unknown") {
					t.Error(r["events"])
				}
				if tc.failure == "rollback_failed" && !strings.Contains(msg, "The core could not roll back automatically") {
					t.Error(msg)
				}
			})
		})
	}
}

func TestCoreRollbackRecord(t *testing.T) {
	for _, mode := range []string{"resume", "not kept", "missing file"} {
		t.Run(mode, func(t *testing.T) {
			f := newCoreRelease(t, "")
			c := workerOrder("order", "v2")
			if err := f.engine.deployPhase(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			c.Record["phase"], c.Record["failure"], c.Record["message"] = "rolling_back", "verify_failed", "the check failed"
			if mode == "not kept" {
				c.Record["rollback_images_kept"] = false
			}
			if mode == "missing file" {
				c.Record["previous_compose_file"] = filepath.Join(f.root, "gone.yaml")
			}
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			coreSnapshot(t, f, "current", coreReplicas("new"))
			outcome := "failed"
			if mode == "resume" {
				outcome = "rolled_back"
			}
			r := f.run(t, change{c.directory, savedDrain(t, c)}, outcome)
			if mode == "resume" {
				if r["message"] != "the check failed. Rolled back to tag v1." || r["failure"] != "verify_failed" {
					t.Fatal(r)
				}
				return
			}
			if r["failure"] != "rollback_failed" || !strings.Contains(r.stringValue("message"), "The core could not roll back automatically") || strings.Contains(f.read(t, "trace"), " up ") {
				t.Error(r["message"])
			}
			if mode == "missing file" && !strings.Contains(r.stringValue("message"), "The compose file that ran before is gone") {
				t.Error(r["message"])
			}
		})
	}
}

func TestCoreSuccessiveBundles(t *testing.T) {
	for _, mode := range []string{"next release", "rollback", "history"} {
		t.Run(mode, func(t *testing.T) {
			f := newCoreRelease(t, "")
			f.bundled(t, true)
			f.put(t, "bundle", "services: {}")
			first := f.run(t, workerOrder("order", "v2"), "succeeded")
			file := first.stringValue("compose_file")
			current := filepath.Join(stateDirectory(), "compose", ".current", "core.yaml")
			if filepath.Base(file) != "core.yaml" || !fileExists(current) || !strings.Contains(f.read(t, "trace"), "-f "+file+" --env-file "+f.engine.envFile+" config -q|v2") {
				t.Fatal(first)
			}
			if mode == "history" {
				if err := os.Remove(current); err != nil {
					t.Fatal(err)
				}
				current = file
			}
			coreSnapshot(t, f, "next", coreReplicas("third"))
			want := "succeeded"
			if mode != "next release" {
				t.Setenv("FAULT", "start")
				want = "rolled_back"
			}
			r := f.run(t, workerOrder("second", "v3"), want)
			if r["previous_compose_file"] != current || r["rollback_images_kept"] != true {
				t.Fatal(r)
			}
			if want == "rolled_back" && !strings.Contains(f.read(t, "trace"), "-f "+current+" --env-file "+f.engine.envFile+" up ") {
				t.Fatal("did not use the previous file")
			}
		})
	}
}
