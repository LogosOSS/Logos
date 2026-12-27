package main

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func resetManagerLayout(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"KIND", "PROJECT_DIR", "PROJECT_NAME", "COMPOSE_FILE", "ENV_FILE", "STATE_DIR", "SERVICE", "CONTAINER",
		"SELF_PROJECT_NAME", "SELF_COMPOSE_FILE", "SELF_SERVICE", "SELF_CONTAINER", "NODE_KEY", "ORCHESTRATOR_URL",
	} {
		t.Setenv("NODE_MANAGER_"+key, "")
	}
}

func TestManagerHostLayout(t *testing.T) {
	resetManagerLayout(t)
	for _, tc := range []struct {
		kind, dir, project, file, selfName, selfFile string
	}{
		{"", "/opt/logos-workernode", "logos-workernode", "docker-compose.yml", "logos-node-manager", "docker-compose.yml"},
		{"core", "/opt/logos", "logos", "docker-compose.yaml", "logos-deployer", "docker-compose.deployer.yml"},
		{"agent_worker", "/opt/logos-agent-worker", "logos-agent-worker", "compose.worker.yaml", "logos-agent-worker-deployer", "docker-compose.deployer.yml"},
	} {
		t.Run(tc.project, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_KIND", tc.kind)
			target, self := configuredEngine(false), configuredEngine(true)
			if target.project != tc.project || target.directory != tc.dir || target.file != filepath.Join(tc.dir, tc.file) {
				t.Error("unexpected target", target)
			}
			if target.envFile != filepath.Join(tc.dir, ".env") || stateDirectory() != filepath.Join(tc.dir, "node-manager") {
				t.Error("unexpected environment or state path")
			}
			project := tc.selfName
			if tc.kind == "" {
				project = target.project
				if target.service != "logos-workernode" || target.container != "logos-workernode" || maintenanceEnabled() {
					t.Error("wrong worker defaults")
				}
			}
			if self.project != project || self.file != filepath.Join(tc.dir, tc.selfFile) || self.service != tc.selfName || self.container != tc.selfName {
				t.Error("unexpected manager", self)
			}
		})
	}
}

func TestWorkerComposeProjectFromDirectory(t *testing.T) {
	resetManagerLayout(t)
	for _, tc := range []struct{ dir, project string }{
		{"/srv/Worker One", "workerone"}, {"/srv/Worker One/.", "workerone"},
		{"/x/My_App", "my_app"}, {"/x/My_App/././", "my_app"}, {"/srv/!!!", "logos-workernode"},
		{"/one/two/..", "logos-workernode"}, {"/one/two/../.", "logos-workernode"},
	} {
		t.Setenv("NODE_MANAGER_PROJECT_DIR", tc.dir)
		target, self := configuredEngine(false), configuredEngine(true)
		if target.directory != tc.dir {
			t.Errorf("changed project path %q to %q", tc.dir, target.directory)
		}
		if target.project != tc.project || target.file != filepath.Join(tc.dir, "docker-compose.yml") {
			t.Errorf("%q derived project %q and file %q", tc.dir, target.project, target.file)
		}
		if self.project != tc.project || self.file != target.file || stateDirectory() != filepath.Join(tc.dir, "node-manager") {
			t.Errorf("wrong self-update or state path for %q", tc.dir)
		}
	}
}

func TestManagerOverridesStaySeparateFromTheWorker(t *testing.T) {
	resetManagerLayout(t)
	t.Setenv("NODE_MANAGER_PROJECT_NAME", "gpu-one")
	t.Setenv("NODE_MANAGER_COMPOSE_FILE", "/custom/worker.yml")
	t.Setenv("NODE_MANAGER_SERVICE", "worker")
	t.Setenv("NODE_MANAGER_CONTAINER", "nm-worker")
	if self := configuredEngine(true); self.project != "gpu-one" || self.file != "/custom/worker.yml" {
		t.Fatal("manager lost worker project")
	}
	t.Setenv("NODE_MANAGER_SELF_PROJECT_NAME", "control")
	t.Setenv("NODE_MANAGER_SELF_COMPOSE_FILE", "/custom/own.yml")
	t.Setenv("NODE_MANAGER_SELF_SERVICE", "manager")
	t.Setenv("NODE_MANAGER_SELF_CONTAINER", "control-instance")
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
	target, self := configuredEngine(false), configuredEngine(true)
	if target.project != "gpu-one" || target.service != "worker" || target.container != "nm-worker" || target.file != "/custom/worker.yml" {
		t.Fatal("self settings affected worker")
	}
	if self.project != "control" || self.service != "manager" || self.container != "control-instance" || self.file != "/custom/own.yml" {
		t.Fatal("ignored self settings")
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", target, self), "fixture-key") {
		t.Error("key in engine settings")
	}
	var output bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(writer)
	t.Setenv("NODE_MANAGER_LOG_LEVEL", "debug")
	infoLog("visible")
	t.Setenv("NODE_MANAGER_LOG_LEVEL", "warning")
	infoLog("hidden")
	if !strings.Contains(output.String(), "visible") || strings.Contains(output.String(), "hidden") {
		t.Error("log level ignored")
	}
}

func TestManagerIntervalsRejectInvalidSeconds(t *testing.T) {
	const fallback = 43 * time.Second
	for _, key := range []string{"DRAIN_TIMEOUT_S", "TURN_TIMEOUT_S", "RECONNECT_TIMEOUT_S", "ORCHESTRATOR_RETRY_WINDOW_S"} {
		for _, raw := range []string{"", "abc", "0", "-5", "0x1p0", "NaN", "Inf", "1e-19", "9223372036.854776"} {
			t.Setenv("NODE_MANAGER_"+key, raw)
			if got := interval(key, fallback, false); got != fallback {
				t.Errorf("%s=%q gives %s, expected fallback", key, raw, got)
			}
		}
	}
	for raw, want := range map[string]time.Duration{
		"0": 0, "-1": fallback, ".125": 125 * time.Millisecond,
		" 1e-3 ": time.Millisecond, "1e-19": fallback, "1e-9": time.Nanosecond,
	} {
		t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", raw)
		if got := interval("STABILITY_WINDOW_S", fallback, true); got != want {
			t.Errorf("stability window %q = %s, want %s", raw, got, want)
		}
	}
}

func TestManagerVerificationUsesItsOwnTimeout(t *testing.T) {
	for _, tc := range []struct {
		value string
		limit time.Duration
	}{
		{"", 180 * time.Second}, {"42", 42 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			fakeDocker(t, `echo '[{"Image":"new","State":{"Running":true,"Health":{"Status":"starting"}}}]'`)
			t.Setenv("NODE_MANAGER_VERIFY_TIMEOUT_S", "90")
			t.Setenv("NODE_MANAGER_SELF_VERIFY_TIMEOUT_S", tc.value)
			t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", fmt.Sprint(tc.limit.Seconds()/3))
			dir := filepath.Join(stateDirectory(), "self-update")
			r := newRecord(dir, "upgrade", "new", "test")
			r["phase"] = "verifying"
			r["target_image_id"] = "new"
			if err := saveRecord(dir, r); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			runSelfUpdate("upgrade")
			assertRecord(t, dir, "upgrade", "failed", "verify_failed")
			if got := time.Since(start); got != tc.limit {
				t.Fatalf("self verification used %s, expected %s", got, tc.limit)
			}
		})
	}
}

func TestWorkerVerificationAndStabilityLimits(t *testing.T) {
	for _, tc := range []struct {
		health, window, outcome string
		elapsed                 time.Duration
	}{
		{"starting", "0", "failed", 90 * time.Second},
		{"healthy", "", "succeeded", time.Minute},
		{"healthy", "0", "succeeded", 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			fakeDocker(t, fmt.Sprintf(`echo '[{"Image":"new","State":{"Running":true,"Health":{"Status":%q}}}]'`, tc.health))
			t.Setenv("NODE_MANAGER_NODE_KEY", "")
			t.Setenv("NODE_MANAGER_VERIFY_TIMEOUT_S", "90")
			t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", tc.window)
			t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "30")
			dir := filepath.Join(stateDirectory(), "deployments")
			c := change{dir, newRecord(dir, "order", "new", "test")}
			c.Record["phase"] = "verifying"
			c.Record["target_image_id"] = "new"
			e := configuredEngine(false)
			start := time.Now()
			if err := e.deployPhase(t.Context(), c); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != tc.elapsed || c.Record["outcome"] != tc.outcome {
				t.Errorf("health %s, stability window %q yielded %s and %s", tc.health, tc.window, got, c.Record["outcome"])
			}
		})
	}
}

func TestManagerMaintenanceLimits(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		elapsed    time.Duration
	}{
		{"TURN_TIMEOUT_S", "", 2 * time.Hour},
		{"TURN_TIMEOUT_S", "60", time.Minute},
		{"DRAIN_TIMEOUT_S", "", 15 * time.Minute},
		{"DRAIN_TIMEOUT_S", "300", 5 * time.Minute},
		{"ORCHESTRATOR_RETRY_WINDOW_S", "", 2 * time.Minute},
		{"RECONNECT_TIMEOUT_S", "", 5 * time.Minute},
	} {
		t.Run(tc.key+"_"+tc.value, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := maintenanceFixture(t, func(call string) (int, string) {
					if call == "release" {
						return 200, "{}"
					}
					switch tc.key {
					case "TURN_TIMEOUT_S":
						return 200, `{"status":"denied"}`
					case "DRAIN_TIMEOUT_S":
						return 200, `{"status":"granted","drained":false}`
					case "ORCHESTRATOR_RETRY_WINDOW_S":
						return 503, `{}`
					default:
						return 200, `{"online":false}`
					}
				})
				t.Setenv("NODE_MANAGER_NODE_KEY", "  fixture-key  ")
				t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "30")
				t.Setenv("NODE_MANAGER_"+tc.key, tc.value)
				start := time.Now()
				if tc.key == "RECONNECT_TIMEOUT_S" {
					c.Record["cordoned_at"] = utcNow()
					if err := verifyReconnect(t.Context(), c); err == nil {
						t.Fatal("missing reconnect timeout")
					}
				} else if err := configuredEngine(false).drain(t.Context(), c); err != nil {
					t.Fatal(err)
				}
				if got := time.Since(start); got != tc.elapsed {
					t.Fatalf("effective limit %s, want %s", got, tc.elapsed)
				}
			})
		})
	}
}

func TestManagerDrainIsOptInAndMaintenanceRequestsHaveADeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c := maintenanceFixture(t, func(call string) (int, string) {
			calls++
			if call != "cordon" || calls > 1 {
				t.Fatal("unexpected maintenance action", call)
			}
			return 200, `{"status":"granted","drained":true}`
		})
		t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "")
		if err := configuredEngine(false).drain(t.Context(), c); err != nil || c.Record["phase"] != "swapping" || calls != 0 {
			t.Fatal("drain enabled without configuration", err, calls)
		}
		t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "true")
		t.Setenv("NODE_MANAGER_ORCHESTRATOR_TIMEOUT_S", "")
		t.Setenv("NODE_MANAGER_NODE_KEY", " fixture-key ")
		transport := http.DefaultTransport
		http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
			deadline, ok := req.Context().Deadline()
			if !ok || time.Until(deadline) != 15*time.Second {
				t.Fatal("wrong maintenance request timeout")
			}
			return transport.RoundTrip(req)
		})
		c.Record["phase"] = "draining"
		if err := configuredEngine(false).drain(t.Context(), c); err != nil || calls != 1 {
			t.Fatal("expected one maintenance call", err, calls)
		}
	})
}

func TestManagerPullTimeout(t *testing.T) {
	for _, raw := range []string{"", "abc", "0", "-5", "0x1p0", "1e-19", "9223372036.854776"} {
		t.Setenv("NODE_MANAGER_PULL_TIMEOUT_S", raw)
		if got := pullTimeout(); got != 1800*time.Second {
			t.Errorf("pull timeout %q gave %s, expected the default", raw, got)
		}
	}
	t.Setenv("NODE_MANAGER_PULL_TIMEOUT_S", " 0.125 ")
	if got := pullTimeout(); got != 125*time.Millisecond {
		t.Errorf("valid override gave %s", got)
	}
}
