package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestProjectReplicaCountsAndArguments(t *testing.T) {
	root := fakeDocker(t, `exit 0`)
	t.Setenv("NODE_MANAGER_KIND", "core")
	t.Setenv("NODE_MANAGER_SCALE_SERVICE", "")
	t.Setenv("NODE_MANAGER_REPLICAS_VARIABLE", "")
	t.Setenv("NODE_MANAGER_ENV_FILE", filepath.Join(root, ".env"))
	e := configuredEngine(false)
	if e.replicas("logos-webservice") != 1 {
		t.Fatal("missing environment file must default to one")
	}
	for _, tc := range []struct {
		web, gateway                 string
		expectedWeb, expectedGateway int
	}{
		{"", "", 1, 1}, {"3", "2", 3, 2}, {"3", "", 3, 1}, {"many", "1", 1, 1}, {"0", "2", 1, 2}, {"-3", "-1", 1, 1},
	} {
		value := "LOGOS_WEBSERVICE_REPLICAS=" + tc.web + "\nLOGOS_GATEWAY_REPLICAS=" + tc.gateway + "\n"
		if err := os.WriteFile(e.envFile, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if e.replicas("logos-webservice") != tc.expectedWeb || e.replicas("logos-gateway") != tc.expectedGateway || e.replicas("logos-db") != 1 {
			t.Fatalf("unexpected replica counts for %q", value)
		}
		if err := e.startProject(t.Context(), change{}, "v2"); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(strings.TrimSpace(readTrace(t, root)), fmt.Sprintf(" up -d --remove-orphans --scale logos-webservice=%d|v2", tc.expectedWeb)) {
			t.Fatal("missing scale setting")
		}
	}
	t.Setenv("NODE_MANAGER_KIND", "agent_worker")
	if err := configuredEngine(false).startProject(t.Context(), change{}, "v2"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.TrimSpace(readTrace(t, root)), " up -d --remove-orphans|v2") {
		t.Fatal("scaled the agent worker")
	}
}

func TestProjectContainerObservations(t *testing.T) {
	for _, tc := range []struct{ mode, problem string }{
		{"empty", ""}, {"one-off", ""}, {"listing", "docker ps failed"}, {"inspection", "docker inspect failed"},
		{"malformed", "unexpected output"}, {"null", "unexpected output"}, {"null entry", "unexpected output"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			root := fakeDocker(t, `
case "$1" in
 ps)
  case "$MODE" in
   empty) exit 0 ;;
   listing) echo 'daemon offline' >&2; exit 1 ;;
   *) echo 'a b' ;;
  esac ;;
 inspect)
  case "$MODE" in
   inspection) echo 'disappeared' >&2; exit 1 ;;
   malformed) echo '["not a container"]' ;;
   null) echo 'null' ;;
   "null entry") echo '[null]' ;;
   *) echo '[{"Id":"a","Config":{"Labels":{"com.docker.compose.service":"app"}}},{"Id":"b","Config":{"Labels":{"com.docker.compose.oneoff":"True"}}}]' ;;
  esac ;;
 *) exit 2 ;;
esac`)
			t.Setenv("MODE", tc.mode)
			e := configuredEngine(false)
			got, err := e.containers(t.Context())
			if tc.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.problem) {
					t.Fatalf("expected %q, got %v", tc.problem, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			trace := readTrace(t, root)
			if !strings.Contains(trace, "label=com.docker.compose.project="+e.project) {
				t.Fatal(trace)
			}
			if tc.mode == "empty" {
				if len(got) != 0 || strings.Contains(trace, "inspect ") {
					t.Fatal(trace)
				}
			} else if len(got) != 1 || got[0].ID != "a" {
				t.Fatal(got)
			}
		})
	}
}

func TestProjectServiceConfigAndFailureLogs(t *testing.T) {
	for _, mode := range []string{"normal", "config error", "failed logs", "long unicode"} {
		t.Run(mode, func(t *testing.T) {
			root := fakeDocker(t, `
case "$*" in
 *'config --services') if test "$MODE" = "config error"; then echo 'file missing' >&2; exit 1;fi; printf '\napp\n\n' ;;
 'ps '*) echo a ;;
 'inspect '*) echo '[{"Id":"a","Config":{"Labels":{"com.docker.compose.service":"app"}},"State":{"Running":true,"Health":{"Status":"unhealthy"}}}]' ;;
 *'logs --no-color --tail 30 app') printf '%s\n' "$TEXT";echo 'error' >&2; if test "$MODE" = "failed logs"; then exit 1;fi ;;
 *) exit 2 ;;
esac`)
			t.Setenv("NODE_MANAGER_KIND", "core")
			t.Setenv("MODE", mode)
			text := "output"
			if mode == "long unicode" {
				text = strings.Repeat("ü界", 3100)
			}
			t.Setenv("TEXT", text)
			c := workerOrder("order", "v2")
			err := configuredEngine(false).verifyProject(t.Context(), c)
			if mode == "config error" {
				if !observationFailed(err) || !strings.Contains(err.Error(), "compose config failed") || strings.Contains(readTrace(t, root), "logs --no-color") {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "app failed") {
				t.Fatal(err)
			}
			assertFailureLog(t, c, text+"\nerror")
		})
	}
}

func assertFailureLog(t *testing.T, c change, combined string) {
	t.Helper()
	full := []rune(combined)
	expected := string(full[max(0, len(full)-6000):])
	got := c.stringValue("failure_logs")
	if !utf8.ValidString(got) || got != expected || snapshot(c.Record)["failure_logs"] != expected {
		t.Fatalf("unexpected log, got %d characters, want %d", utf8.RuneCountInString(got), utf8.RuneCountInString(expected))
	}
}

func TestWorkerFailureLogKeepsBothStreams(t *testing.T) {
	fakeDocker(t, `printf '%s\n' "$TEXT"; echo 'failure' >&2; exit 1`)
	text := strings.Repeat("界", 6050)
	t.Setenv("TEXT", text)
	c := workerOrder("order", "v2")
	c.captureLogs(t.Context(), configuredEngine(false))
	assertFailureLog(t, c, text+"\nfailure")
}

func TestProjectBindSharedByAnInactiveService(t *testing.T) {
	root := fakeDocker(t, `
case "$*" in
 *'config --format json') echo '{"services":{
 "inactive":{"image":"absent:v2","volumes":[{"type":"bind","source":"/required","bind":{"create_host_path":false}}]},
 "running":{"image":"installed:v2","volumes":[{"type":"bind","source":"/required","bind":{"create_host_path":false}}]}}}' ;;
 'create '*' absent:v2 true') echo 'No such image' >&2;exit 1 ;;
 'create '*' installed:v2 true') echo 'bind source path does not exist' >&2;exit 1 ;;
 *) exit 2 ;;
esac`)
	err := configuredEngine(false).checkBindSources(t.Context(), "v2")
	if err == nil || !strings.Contains(err.Error(), "running: /required") || !strings.Contains(err.Error(), "inactive: /required") {
		t.Fatalf("a missing shared source was overlooked: %v", err)
	}
	if strings.Count(readTrace(t, root), "installed:v2 true") != 1 {
		t.Fatal("expected a single check with the installed image")
	}
}

func TestProjectRollbackRetainsOriginalTags(t *testing.T) {
	for _, mode := range []string{"release", "already rolled back", "full disk", "config failed", "image lost", "no previous tag", "tie"} {
		t.Run(mode, func(t *testing.T) {
			root := fakeDocker(t, `
case "$*" in
 'tag '*) if test "$MODE" = "full disk"; then echo 'no space left on device' >&2;exit 1;fi ;;
 *'config --images') if test "$MODE" = "config failed";then exit 1;fi; printf 'repo:%s\ncache:3\n' "$IMAGE_TAG";;
 'image inspect '*)
 case "$*" in
 *repo:v1) if test "$MODE" = "image lost";then echo 'No such image' >&2;exit 1;fi;echo app ;;
 *repo:*) echo app ;;
 *) echo cache ;;
 esac ;;
 *) exit 2 ;;
esac`)
			t.Setenv("MODE", mode)
			item := func(ref, id string) containerInfo { c := containerInfo{Image: id}; c.Config.Image = ref; return c }
			app := item("repo:v1", "app")
			if mode == "already rolled back" {
				app.Config.Image = "repo:" + rollbackTag
			}
			items := []containerInfo{app, app, item("cache:3", "cache"), item("db", "db")}
			if mode == "tie" {
				items = []containerInfo{app, item("cache:3", "cache"), item("cache:3", "cache"), app}
			}
			previous, err := keepCoreImages(t.Context(), items)
			if mode == "full disk" {
				if err == nil || !strings.Contains(err.Error(), "could not be kept for a rollback") || !strings.Contains(err.Error(), "no space left") {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "already rolled back" {
				if previous != "" {
					t.Fatal(previous)
				}
				return
			}
			if previous != "v1" || strings.Count(readTrace(t, root), "tag app repo:"+rollbackTag) != 1 {
				t.Fatal(previous)
			}
			if mode == "no previous tag" {
				previous = ""
			}
			got := configuredEngine(false).coreRollbackTag(t.Context(), previous)
			want := rollbackTag
			if mode == "release" || mode == "tie" {
				want = "v1"
			}
			if got != want {
				t.Fatalf("got %s, expected %s", got, want)
			}
		})
	}
}

func TestProjectCleanupOnlyUsesDockerAfterSuccessfulCoreDeploy(t *testing.T) {
	root := fakeDocker(t, `
case "$1" in
 ps) echo 'id' ;;
 inspect) echo '[{"Id":"id","Config":{"Labels":{"com.docker.compose.service":"logos-agent"},"Env":["LOGOS_AGENT_WORKSPACE_IMAGE=registry.example/workspace:v2"]},"State":{"Running":true}}]' ;;
 image|pull) ;;
 *) exit 2 ;;
esac`)
	t.Setenv("NODE_MANAGER_KIND", "core")
	e := configuredEngine(false)
	c := workerOrder("order", "v2")
	c.Record["outcome"] = "failed"
	e.cleanDeployment(t.Context(), c)
	if _, err := os.Stat(filepath.Join(root, "trace")); !os.IsNotExist(err) {
		t.Fatal("cleaned up after failure")
	}
	c.Record["outcome"] = "succeeded"
	e.cleanDeployment(t.Context(), c)
	trace := readTrace(t, root)
	if !strings.Contains(trace, "image prune -af|") || !strings.Contains(trace, "pull registry.example/workspace:v2|") {
		t.Fatal(trace)
	}
}

func TestProjectBindDiagnostics(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"bad command", "variable not set"},
		{"bad JSON", "valid services object"},
		{"denied", "could not be checked"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			fakeDocker(t, `
case "$*" in
 *'config --format json')
 case "$MODE" in
 "bad command") echo 'variable not set' >&2;exit 1 ;;
 "bad JSON") echo 'not JSON' ;;
 *) echo '{"services":{"app":{"image":"app:v2","volumes":[{"type":"bind","source":"/required","bind":{"create_host_path":false}}]}}}' ;;
 esac ;;
 'create '*) echo 'permission denied' >&2;exit 1 ;;
 *) exit 2 ;;
esac`)
			t.Setenv("MODE", tc.mode)
			err := configuredEngine(false).checkBindSources(t.Context(), "v2")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if tc.mode == "denied" && !strings.Contains(err.Error(), "permission denied") {
				t.Fatal(err)
			}
		})
	}
}
