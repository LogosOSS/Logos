package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDrainingHonorsPersistedDeadlineAndReleasesCordon(t *testing.T) {
	for _, tc := range []struct {
		name, reply, failure, phase string
		previous                    bool
		code                        int
	}{
		{"drained", `{"status":"granted","drained":true,"session_id":"lane","in_flight":{"orchestrator":1,"worker":3},"sole_replica_models":["model"]}`, "", "swapping", false, 200},
		{"turn", `{"status":"denied","reason":"calibrating"}`, "drain_blocked", "done", false, 200},
		{"deadline", `{"status":"granted","drained":false}`, "drain_timeout", "done", true, 200},
		{"lost-contact", `{"detail":"unavailable"}`, "drain_unknown", "done", true, 403},
		{"unavailable-before-cordon", `{"detail":"unavailable"}`, "", "swapping", false, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, "echo 'No such container' >&2; exit 1\n")
			released := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/release") {
					released <- struct{}{}
					fmt.Fprint(w, "{}")
					return
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.reply)
			}))
			defer server.Close()
			t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "true")
			t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
			t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", server.URL)
			dir := filepath.Join(stateDirectory(), "deployments")
			c := change{dir, newRecord(dir, "r", "v", "test")}
			c.Record["phase"] = "draining"
			c.Record["drain_requested_at"] = "2000-01-01T00:00:00Z"
			if tc.previous {
				c.Record["cordoned_at"] = "2000-01-01T00:00:00Z"
			}
			if err := configuredEngine(false).drain(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			got, err := loadRecord(dir, "r")
			if err != nil || got.stringValue("failure") != tc.failure || got.stringValue("phase") != tc.phase {
				t.Fatalf("saved %v (%v)", got, err)
			}
			if tc.previous && (len(released) != 1 || got.stringValue("cordon_released_at") == "") {
				t.Fatal("did not release its persisted cordon")
			}
			if tc.name == "drained" && (got["drained_requests"] != float64(3) || got["session_before"] != "lane") {
				t.Fatal("lost worker session or request count")
			}
		})
	}
}

func TestReconnectNeedsFreshSessionAndFirstStatus(t *testing.T) {
	fakeDocker(t, "exit 1")
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
	t.Setenv("NODE_MANAGER_RECONNECT_TIMEOUT_S", ".04")
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch seen.Add(1) {
		case 1:
			fmt.Fprint(w, `{"online":true,"session_id":"old","first_status_received":true}`)
		case 2:
			fmt.Fprint(w, `{"online":true,"session_id":"new","first_status_received":false}`)
		default:
			fmt.Fprint(w, `{"online":true,"session_id":"new","first_status_received":true}`)
		}
	}))
	defer srv.Close()
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", srv.URL)
	c := change{t.TempDir(), Record{"cordoned_at": utcNow(), "session_before": "old", "id": "r"}}
	if err := verifyReconnect(context.Background(), c); err != nil || seen.Load() != 3 {
		t.Fatal(err, seen.Load())
	}
}

func TestMissingHelperRecoversPersistedSwapSafely(t *testing.T) {
	for _, tc := range []struct {
		phase, found, outcome, failure string
		kept                           bool
	}{
		{"swapping", "target", "succeeded", "", true},
		{"rolling_back", "target", "failed", "rollback_failed", false},
		{"swapping", "previous", "failed", "helper_failed", false},
		{"rolling_back", "previous", "rolled_back", "verify_failed", false},
		{"verifying", "unexpected", "failed", "internal_error", false},
	} {
		t.Run(tc.phase+"_"+tc.found, func(t *testing.T) {
			root := fakeDocker(t, `case "$*" in *'inspect --type container nm-self-update') echo 'No such' >&2; exit 1 ;; *'inspect --type container'*) cat "$NODE_MANAGER_PROJECT_DIR/info" ;; esac`)
			e := configuredEngine(true)
			dir := filepath.Join(stateDirectory(), "self-update")
			c := change{dir, newRecord(dir, "upgrade", "v2", "test")}
			c.Record["phase"] = tc.phase
			c.Record["handed_over_at"] = utcNow()
			c.Record["previous_image_id"] = "previous"
			c.Record["target_image_id"] = "target"
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal([]containerInfo{{Image: tc.found}})
			os.WriteFile(filepath.Join(root, "info"), data, 0600)
			busy, err := watchHelper(context.Background(), e, c)
			if busy || err != nil {
				t.Fatal(busy, err)
			}
			assertRecord(t, dir, "upgrade", tc.outcome, tc.failure)
			r, _ := loadRecord(dir, "upgrade")
			if r["previous_kept"] != tc.kept {
				t.Fatalf("kept: %v", r["previous_kept"])
			}
			trace, _ := os.ReadFile(filepath.Join(root, "trace"))
			if strings.Contains(string(trace), "--label io.logos.self-update-kept=upgrade") != tc.kept {
				t.Fatalf("unexpected pinning: %s", trace)
			}
		})
	}
}

func TestFreshAndLegacyReleaseBundlesResolveAndRecoverImmutableImagePins(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		t.Run(fmt.Sprint(standalone), func(t *testing.T) {
			t.Setenv("IMAGE_TAG", "")
			root := fakeDocker(t, `
case "$*" in
 'pull reg/logos-agent:'v) printf 'Digest: sha256:%064d\n' 1 ;;
 'pull reg/logos-agent-workspace:'v) ;;
 'image inspect --format {{json .RepoDigests}} reg/logos-agent-workspace:v') printf '["other/repo@sha256:%064d","reg/logos-agent-workspace@sha256:%064d"]\n' 1 2 ;;
 'pull reg/logos-agent-model-relay:'v) printf 'Digest: sha256:%064d\n' 3 ;;
 'image inspect --format {{json .Config.Labels}}'*) echo '{"io.logos.compose-bundle":"1"}' ;;
 'cp '*) cp "$NODE_MANAGER_PROJECT_DIR/bundle" "$3" ;;
 'compose '*)
     test "$REGISTRY" = reg
     test "$LOGOS_AGENT_IMAGE_SHA256" = "$(printf '%064d' 1)"
     test "$LOGOS_AGENT_WORKSPACE_IMAGE_SHA256" = "$(printf '%064d' 2)"
     case "$*" in
       *" -f $NODE_MANAGER_STATE_DIR/compose/r/agent-worker.yaml "*) ;;
       *) exit 2 ;;
     esac
     case "$*" in
       *" config -q") test "$IMAGE_TAG" = v ;;
       *" config --services"|*" logs agent-worker") test -z "${IMAGE_TAG:-}" ;;
       *) exit 2 ;;
     esac
     ;;
esac`)
			t.Setenv("NODE_MANAGER_KIND", "agent_worker")
			os.WriteFile(filepath.Join(root, ".env"), []byte("REGISTRY=reg\n"), 0600)
			bundle := "services: {}\n"
			if standalone {
				bundle = "services:\n  relay:\n    image: ${LOGOS_AGENT_MODEL_RELAY_IMAGE:-runner}\n"
			}
			os.WriteFile(filepath.Join(root, "bundle"), []byte(bundle), 0600)
			dir := filepath.Join(stateDirectory(), "deployments")
			c := change{dir, newRecord(dir, "r", "v", "test")}
			e := configuredEngine(false)
			if err := e.prepare(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			if standalone && e.pins["LOGOS_AGENT_MODEL_RELAY_IMAGE"] == "" {
				t.Fatal("missing model relay pin")
			}
			if !standalone && e.pins["LOGOS_AGENT_MODEL_RELAY_IMAGE"] != "" {
				t.Fatal("legacy bundle requested a model relay")
			}
			trace, _ := os.ReadFile(filepath.Join(root, "trace"))
			if strings.Contains(string(trace), "pull reg/logos-agent-model-relay:") != standalone {
				t.Fatal(string(trace))
			}
			// A resumed application order keeps the original registry, bundle and image pins.
			old, err := loadRecord(dir, "r")
			if err != nil || old["compose_settled"] != true {
				t.Fatal(old, err)
			}
			os.WriteFile(filepath.Join(root, ".env"), []byte("REGISTRY=moved\n"), 0600)
			other := configuredEngine(false)
			if err := other.prepare(context.Background(), change{dir, old}); err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(filepath.Join(root, "trace"))
			if string(trace) != string(after) || other.pins["REGISTRY"] != "reg" || other.activeFile != e.activeFile {
				t.Fatal("restart fetched a new bundle or new pins")
			}
			old["phase"] = "verifying"
			other = configuredEngine(false)
			if err := other.prepare(t.Context(), change{dir, old}); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"config", "--services"}, {"logs", "agent-worker"}} {
				if _, err := other.compose(t.Context(), queryTimeout, "", args...); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDeploymentReentryAndObservationErrors(t *testing.T) {
	root := fakeDocker(t, `
case "$1" in
 inspect) test -f "$NODE_MANAGER_PROJECT_DIR/info" || exit 2; cat "$NODE_MANAGER_PROJECT_DIR/info" ;;
 *) echo "unexpected command: $*" >&2; exit 2 ;;
esac`)
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "r", "v2", "test")}
	c.Record["phase"] = "verifying"
	c.Record["previous_image_id"] = "old"
	c.Record["target_image_id"] = "new"
	e := configuredEngine(false)
	if err := e.deployPhase(context.Background(), c); !observationFailed(err) || c.stringValue("phase") != "verifying" {
		t.Fatal("inspection failure caused a rollback", err)
	}
	c.Record["phase"] = "swapping"
	c.Record["previous_container_id"] = "old-container"
	os.WriteFile(filepath.Join(root, "info"), []byte(`[{"Id":"replaced","Image":"new","State":{"Running":true}}]`), 0600)
	if err := e.deployPhase(context.Background(), c); err != nil || c.stringValue("phase") != "verifying" || c.stringValue("new_container_id") != "replaced" {
		t.Fatal(err, c)
	}
	trace, _ := os.ReadFile(filepath.Join(root, "trace"))
	if strings.Contains(string(trace), " up ") || strings.Contains(string(trace), "tag ") {
		t.Fatalf("repeated replacement: %s", trace)
	}
	if elapsed("broken") != 0 || elapsed(time.Now().Add(time.Hour).Format(time.RFC3339)) != 0 {
		t.Fatal("invalid deadline")
	}
}

func TestReacquiredCordonTracksOnlyTheNewGrant(t *testing.T) {
	fakeDocker(t, "echo 'No such container' >&2; exit 1\n")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"status":"granted","in_flight":{"worker":"9"}}`)
		case 2:
			fmt.Fprint(w, `{"status":"denied","reason":"another worker"}`)
		default:
			fmt.Fprint(w, `{"status":"granted","drained":true,"session_id":"new","in_flight":{"orchestrator":2}}`)
		}
	}))
	defer server.Close()
	t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "true")
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
	t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", server.URL)
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "retry", "v2", "test")}
	c.Record["phase"] = "draining"
	ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
	defer cancel()
	if err := configuredEngine(false).drain(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, err := loadRecord(dir, "retry")
	if err != nil || calls.Load() != 3 || got["drained_requests"] != 2.0 || got["phase"] != "swapping" || got["session_before"] != "new" || got.stringValue("drain_requested_at") == "" {
		t.Fatal(err, got, calls.Load())
	}
}

func TestSelfUpdateHandOffReentersAfterTheManagerHasChanged(t *testing.T) {
	root := fakeDocker(t, `case "$1" in
inspect)
 case "$*" in
   *nm-self-update*) echo 'No such container' >&2; exit 1 ;;
   *) cat "$NODE_MANAGER_PROJECT_DIR/info";;
 esac ;;
compose)
 case "$*" in
   *'config --images'*) echo repo:release ;;
   *' pull '*) ;;
   *) exit 2 ;;
 esac ;;
image) echo target ;;
run) echo launched ;;
*) exit 3 ;;
esac`)
	dir := filepath.Join(stateDirectory(), "self-update")
	t.Setenv("NODE_MANAGER_SELF_COMPOSE_FILE", filepath.Join(root, "fixture.yaml"))
	e := configuredEngine(true)
	if err := os.WriteFile(e.file, []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	write := func(id, image string) {
		t.Helper()
		var me containerInfo
		me.ID, me.Image, me.Config.Image = id, image, "repo:release"
		me.Config.Labels = map[string]string{projectLabel: e.project, serviceLabel: e.service}
		me.State.Running = true
		raw, err := json.Marshal([]containerInfo{me})
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(root, "info"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(host, "previous")
	for i, id := range []string{"superseded", "latest"} {
		r := newRecord(dir, id, "release", "fixture")
		r["requested_at"] = fmt.Sprintf("2026-03-01T00:00:0%dZ", i)
		if _, err := submitRecord(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	for i, step := range []struct{ pending, busy bool }{{true, false}, {false, false}, {false, true}} {
		busy, err := processSelfUpdates(t.Context(), step.pending)
		if err != nil || busy != step.busy {
			t.Fatal(i, busy, err)
		}
	}
	assertRecord(t, dir, "superseded", "unchanged", "")
	record, err := loadRecord(dir, "latest")
	if err != nil || record["phase"] != "handed_over" || record["previous_image_id"] != "previous" || record["target_image_id"] != "target" {
		t.Fatal("incomplete handover", err)
	}
	write("replacement", "target")
	for range 2 {
		if result := runSelfUpdate("latest"); result != 0 {
			t.Fatal(result)
		}
	}
	assertRecord(t, dir, "latest", "succeeded", "")
	trace, err := os.ReadFile(filepath.Join(root, "trace"))
	if err != nil || strings.Contains(string(trace), " up ") || strings.Count(string(trace), "self-update-run latest") != 1 {
		t.Fatal("swap or handover repeated", err)
	}
}
