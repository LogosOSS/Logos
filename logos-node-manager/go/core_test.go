package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoreVerificationWaitsOnlyForExistingUnhealthyContainers(t *testing.T) {
	for _, tc := range []struct{ name, id, next, timeout, want string }{
		{"existing recovers", "old", "healthy", "5", ""},
		{"existing remains unhealthy", "old", "unhealthy", ".05", "not ready after"},
		{"replacement fails immediately", "new", "healthy", "5", "failed the container health check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fakeDocker(t, `
case "$*" in
    'ps '*) echo ids ;;
    'inspect '*) cat "$NODE_MANAGER_PROJECT_DIR/current"; cp "$NODE_MANAGER_PROJECT_DIR/next" "$NODE_MANAGER_PROJECT_DIR/current" ;;
    *'config --services') echo logos-db ;;
esac`)
			t.Setenv("NODE_MANAGER_KIND", "core")
			t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", tc.timeout)
			for name, health := range map[string]string{"current": "unhealthy", "next": tc.next} {
				items, err := json.Marshal([]containerInfo{projectService("logos-db", tc.id, health)})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, name), items, 0600); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(stateDirectory(), "deployments")
			c := change{dir, newRecord(dir, "health", "tag", "test")}
			c.Record["previous_container_ids"] = []string{"old"}
			err := configuredEngine(false).verifyProject(context.Background(), c)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestProjectChecksRequiredBindSourcesBeforeSwap(t *testing.T) {
	for _, tc := range []struct{ scenario, want string }{
		{"allowed", ""}, {"missing", "api: /token"}, {"not-pulled", ""},
		{"docker-error", "denied"}, {"bad-compose", "config"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			root := fakeDocker(t, `
case "$*" in
    *'config --format json')
        if [ "$SCENARIO" = bad-compose ]; then echo unexpected; exit 0; fi
        echo '{"services":{
            "api":{"image":"app:v2","volumes":[
                {"type":"bind","source":"/automatic","bind":{"create_host_path":true}},
                {"type":"volume","source":"volume"},
                {"type":"bind","source":"/token","bind":{"create_host_path":false}}]},
            "worker":{"image":"app:v2","volumes":[
                {"type":"bind","source":"/token","bind":{"create_host_path":false}}]}}}' ;;
    'create '*)
        case "$SCENARIO" in
            missing) echo 'bind source path does not exist' >&2; exit 1 ;;
            not-pulled) echo 'No such image' >&2; exit 1 ;;
            docker-error) echo 'denied' >&2; exit 1 ;;
        esac ;;
esac`)
			t.Setenv("NODE_MANAGER_KIND", "core")
			t.Setenv("SCENARIO", tc.scenario)
			dir := filepath.Join(stateDirectory(), "deployments")
			c := change{dir, newRecord(dir, "bind", "v2", "test")}
			c.Record["phase"] = "pulling"
			e := configuredEngine(false)
			if err := e.deployPhase(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if c.stringValue("phase") != "draining" {
					t.Fatal(c)
				}
			} else if c.stringValue("failure") != "pull_failed" || !strings.Contains(c.stringValue("message"), tc.want) {
				t.Fatalf("want pull_failed containing %q, got %v", tc.want, c)
			}
			trace := readTrace(t, root)
			if !strings.Contains(trace, " pull|v2") || !strings.Contains(trace, "config --format json|v2") || strings.Contains(trace, " up ") {
				t.Fatalf("unexpected preflight: %s", trace)
			}
			if tc.scenario == "allowed" && (strings.Count(trace, "create --pull never --network none") != 1 || !strings.Contains(trace, "source=/token,") || !strings.Contains(trace, "rm -f nm-bind-check-") || strings.Contains(trace, "/automatic")) {
				t.Fatalf("unexpected bind check: %s", trace)
			}
			if tc.scenario == "missing" && !strings.Contains(c.stringValue("message"), "worker: /token") {
				t.Fatal(c)
			}
		})
	}
}

func readTrace(t *testing.T, root string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "trace"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

const coreDocker = `
case "$*" in
    'ps '*) echo ids ;;
    'inspect '*) cat "$NODE_MANAGER_PROJECT_DIR/current" ;;
    'tag '*)
        if [ "$SCENARIO" = tag-failed ]; then exit 1; fi ;;
    *'config --format json') echo '{"services":{"logos-db":{"image":"reg/db:v2"}}}' ;;
    *'config --services') echo logos-db ;;
    *'config --images') echo "reg/db:$IMAGE_TAG" ;;
    'image inspect '*)
        case "$*" in
            *:v1) if [ "$SCENARIO" = moved ]; then echo moved; exit 0; fi ;;
        esac
        echo saved ;;
    *' up '*)
        if [ "$IMAGE_TAG" = v2 ]; then
            if [ "$SCENARIO" != verify-failed ]; then echo "start refused" >&2; exit 1; fi
            cp "$NODE_MANAGER_PROJECT_DIR/unhealthy" "$NODE_MANAGER_PROJECT_DIR/current"
        elif [ "$SCENARIO" = rollback-failed ]; then exit 1
        elif [ "$SCENARIO" = rollback-unhealthy ]; then cp "$NODE_MANAGER_PROJECT_DIR/unhealthy" "$NODE_MANAGER_PROJECT_DIR/current"
        else cp "$NODE_MANAGER_PROJECT_DIR/recovered" "$NODE_MANAGER_PROJECT_DIR/current"; fi ;;
    *'logs --no-color'*) echo incident ;;
esac`

func coreDeployment(t *testing.T, scenario string) (string, engine, change) {
	t.Helper()
	root := fakeDocker(t, coreDocker)
	t.Setenv("NODE_MANAGER_KIND", "core")
	t.Setenv("SCENARIO", scenario)
	t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", ".2")
	for file, health := range map[string]string{"current": "healthy", "unhealthy": "unhealthy", "recovered": "healthy"} {
		info := projectService("logos-db", file, health)
		info.Image, info.Config.Image = "saved", "reg/db:v1"
		if scenario == "previous-rollback" {
			info.Config.Image = "reg/db:node-manager-rollback"
		}
		bytes, err := json.Marshal([]containerInfo{info})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, file), bytes, 0600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(stateDirectory(), "deployments")
	return root, configuredEngine(false), change{dir, newRecord(dir, "next", "v2", "test")}
}

func TestCoreRollsBackRejectedReleases(t *testing.T) {
	for _, tc := range []struct{ scenario, outcome, failure, tag string }{
		{"swap-failed", "rolled_back", "swap_failed", "v1"},
		{"verify-failed", "rolled_back", "verify_failed", "v1"},
		{"moved", "rolled_back", "swap_failed", "node-manager-rollback"},
		{"previous-rollback", "rolled_back", "swap_failed", "node-manager-rollback"},
		{"tag-failed", "failed", "swap_failed", ""},
		{"rollback-failed", "failed", "rollback_failed", "v1"},
		{"rollback-unhealthy", "failed", "rollback_failed", "v1"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			root, e, c := coreDeployment(t, tc.scenario)
			if err := e.deploy(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			got, err := loadRecord(c.directory, "next")
			if err != nil {
				t.Fatal(err)
			}
			if got.stringValue("outcome") != tc.outcome || got.stringValue("failure") != tc.failure {
				t.Fatalf("want %s/%s, got %s/%s", tc.outcome, tc.failure, got.stringValue("outcome"), got.stringValue("failure"))
			}
			if tc.scenario == "verify-failed" && got.stringValue("failure_logs") != "incident" {
				t.Fatalf("failure logs lost: %v", got)
			}
			trace := readTrace(t, root)
			if kept, pull := strings.Index(trace, "tag saved reg/db:node-manager-rollback"), strings.Index(trace, " pull|v2"); kept < 0 || kept > pull || strings.Contains(trace, "image prune") {
				t.Fatalf("image retention: %s", trace)
			}
			if tc.tag == "" {
				if strings.Count(trace, " up ") != 1 {
					t.Fatalf("unexpected rollback: %s", trace)
				}
			} else if !strings.Contains(trace, "--scale logos-webservice=1|"+tc.tag+"\n") || strings.Contains(trace, "--force-recreate") {
				t.Fatalf("rollback tag: %s", trace)
			}
		})
	}
}

func TestCoreResumesRollbackWithLastGoodCompose(t *testing.T) {
	for _, scenario := range []string{"current", "history", "first", "missing", "not-kept", "internal-error"} {
		t.Run(scenario, func(t *testing.T) {
			root, e, c := coreDeployment(t, scenario)
			ctx := context.Background()
			prev := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
			if scenario == "history" {
				prev = filepath.Join(stateDirectory(), "compose", "old", e.bundleName())
				old := newRecord(c.directory, "old", "v1", "test")
				old["phase"], old["outcome"], old["compose_file"] = "done", "succeeded", prev
				if err := saveRecord(c.directory, old); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "first" {
				if err := atomicFile(prev, []byte("services: {}")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(e.envFile, []byte("NODE_MANAGER_COMPOSE_FROM_TAG=true\n"), 0600); err != nil {
				t.Fatal(err)
			}
			next := filepath.Join(stateDirectory(), "compose", "next", e.bundleName())
			if err := atomicFile(next, []byte("services: {}")); err != nil {
				t.Fatal(err)
			}
			c.Record["compose_file"], c.Record["compose_settled"] = next, true
			if err := e.prepare(ctx, c); err != nil {
				t.Fatal(err)
			}
			if err := e.deployPhase(ctx, c); err != nil {
				t.Fatal(err)
			}
			c.Record["phase"] = "swapping"
			if scenario == "internal-error" {
				c.Record["attempts"] = 2
				if err := c.save(); err != nil {
					t.Fatal(err)
				}
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				recordError(cancelled, c, e, context.DeadlineExceeded)
			} else if err := e.deployPhase(ctx, c); err != nil {
				t.Fatal(err)
			}
			saved, err := loadRecord(c.directory, "next")
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "first" {
				if saved.stringValue("outcome") != "failed" || saved["rollback_images_kept"] == true {
					t.Fatal(saved)
				}
				return
			}
			if saved.stringValue("phase") != "rolling_back" || saved.stringValue("previous_compose_file") != prev || saved["rollback_images_kept"] != true {
				t.Fatalf("missing recovery state: %v", saved)
			}
			if scenario == "missing" {
				if err := os.Remove(prev); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "not-kept" {
				saved["rollback_images_kept"] = false
			}
			if err := os.Remove(next); err != nil {
				t.Fatal(err)
			}
			if err := configuredEngine(false).deploy(ctx, change{c.directory, saved}); err != nil {
				t.Fatal(err)
			}
			trace := readTrace(t, root)
			if scenario == "missing" || scenario == "not-kept" {
				if saved.stringValue("failure") != "rollback_failed" || strings.Count(trace, " up ") != 1 {
					t.Fatalf("unavailable rollback %v: %s", saved, trace)
				}
				return
			}
			if saved.stringValue("outcome") != "rolled_back" || !strings.Contains(trace, "-f "+prev+" --env-file "+e.envFile+" up ") {
				t.Fatalf("resume: %v %s", saved, trace)
			}
		})
	}
}

func TestCoreRemembersOnlySuccessfulComposeFiles(t *testing.T) {
	_, e, c := coreDeployment(t, "remember")
	current := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
	source := filepath.Join(stateDirectory(), "compose", "next", e.bundleName())
	if err := atomicFile(source, []byte("services: {}")); err != nil {
		t.Fatal(err)
	}
	c.Record["compose_file"] = source
	if err := c.finish("succeeded", "", ""); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(current); err != nil || string(raw) != "services: {}" {
		t.Fatal(string(raw), err)
	}
	c.Record["compose_file"] = ""
	for _, outcome := range []string{"failed", "rolled_back"} {
		if err := c.finish(outcome, "", ""); err != nil {
			t.Fatal(err)
		}
		if !fileExists(current) {
			t.Fatalf("lost previous bundle after %s", outcome)
		}
	}
	if err := c.finish("unchanged", "", ""); err != nil {
		t.Fatal(err)
	}
	if fileExists(current) {
		t.Fatal("host compose must replace the last release bundle")
	}
}

func TestCoreRollbackChecksEachImageBeforeReusingRelease(t *testing.T) {
	root := fakeDocker(t, `
case "$*" in
    *'config --images') printf '%s\n' "reg:5000/db:$IMAGE_TAG" "reg:5000/api:$IMAGE_TAG" ;;
    'image inspect '*)
        case "$*" in
            *api:v1) echo moved ;;
            *api:*) echo api ;;
            *) echo db ;;
        esac ;;
esac`)
	ctx := context.Background()
	var items []containerInfo
	for _, s := range []struct{ name, tag string }{{"db", "v1"}, {"api", "v1"}, {"api", "v1"}, {"other", "v2"}} {
		info := containerInfo{Image: s.name}
		info.Config.Image = "reg:5000/" + s.name + ":" + s.tag
		items = append(items, info)
	}
	tag, err := keepCoreImages(ctx, items)
	if err != nil || tag != "v1" {
		t.Fatal(tag, err)
	}
	if got := configuredEngine(false).coreRollbackTag(ctx, tag); got != "node-manager-rollback" {
		t.Fatalf("tag moved for one service, got %s", got)
	}
	trace := readTrace(t, root)
	if strings.Count(trace, "tag api reg:5000/api:node-manager-rollback") != 1 {
		t.Fatalf("duplicate image retention: %s", trace)
	}
}
