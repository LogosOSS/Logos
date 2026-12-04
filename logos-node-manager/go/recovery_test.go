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
			root := fakeDocker(t, `
case "$*" in
 'pull reg/logos-agent:'v) printf 'Digest: sha256:%064d\n' 1 ;;
 'pull reg/logos-agent-workspace:'v) printf 'Digest: sha256:%064d\n' 2 ;;
 'pull reg/logos-agent-model-relay:'v) printf 'Digest: sha256:%064d\n' 3 ;;
 'image inspect --format {{json .Config.Labels}}'*) echo '{"io.logos.compose-bundle":"1"}' ;;
 'cp '*) cp "$NODE_MANAGER_PROJECT_DIR/bundle" "$3" ;;
 'compose '*)
     test "${LOGOS_AGENT_IMAGE_SHA256:-}" != "" && test "${LOGOS_AGENT_WORKSPACE_IMAGE_SHA256:-}" != ""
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
			old, _ := loadRecord(dir, "r")
			os.WriteFile(filepath.Join(root, ".env"), []byte("REGISTRY=moved\n"), 0600)
			other := configuredEngine(false)
			if err := other.prepare(context.Background(), change{dir, old}); err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(filepath.Join(root, "trace"))
			if string(trace) != string(after) || other.pins["REGISTRY"] != "reg" || other.activeFile != e.activeFile {
				t.Fatal("restart fetched a new bundle or new pins")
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
