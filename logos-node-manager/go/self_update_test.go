package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelfUpdateAfterDeployment(t *testing.T) {
	f := selfFixture(t, "exit 1")
	e := configuredEngine(false)
	for _, tc := range []struct {
		id, enabled, phase, outcome string
		queued                      bool
	}{
		{"success", "true", "done", "succeeded", true},
		{"same", "yes", "done", "unchanged", true},
		{"failed", "true", "done", "failed", false},
		{"restored", "true", "done", "rolled_back", false},
		{"disabled", "false", "done", "succeeded", false},
		{"unfinished", "true", "verifying", "succeeded", false},
	} {
		f.put(t, ".env", "NODE_MANAGER_SELF_UPDATE="+tc.enabled)
		deployment := workerOrder(tc.id, "v2")
		deployment.Record["outcome"], deployment.Record["phase"] = tc.outcome, tc.phase
		if err := enqueueSelfUpdate(deployment, e); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(stateDirectory(), "self-update")
		record, err := loadRecord(dir, tc.id)
		if err != nil || (record != nil) != tc.queued {
			t.Errorf("%s unexpected update: %v", tc.id, err)
			continue
		}
		if !tc.queued {
			continue
		}
		if record["phase"] != "queued" || record["tag"] != "v2" || record["requested_by"] != "deployment "+tc.id {
			t.Error("wrong queued update")
		}
		record["phase"], record["outcome"], record["future_field"] = "done", "failed", true
		if err = saveRecord(dir, record); err != nil {
			t.Fatal(err)
		}
		if err = enqueueSelfUpdate(deployment, e); err != nil {
			t.Fatal(err)
		}
		r := storedUpdate(t, change{dir, record})
		if r["outcome"] != "failed" || r["tag"] != "v2" || r["future_field"] != true {
			t.Error("requeued a prior failure or lost a newer field")
		}
	}
}

func TestSelfUpdateHelperSettings(t *testing.T) {
	for _, key := range []string{"PROJECT_DIR", "STATE_DIR", "NODE_KEY", "DEPLOYER_KEY", "SOME_TOKEN", "PASSWORD", "SECRET"} {
		t.Setenv("NODE_MANAGER_"+key, "private-value")
	}
	args := strings.Join(helperArgs(&containerInfo{ID: "first", Image: "old"}, "upgrade"), " ")
	for _, part := range []string{
		"run -d", "--init", "--network none", "--read-only", "--cap-drop ALL", "--cap-add DAC_OVERRIDE",
		"--security-opt no-new-privileges:true", "--volumes-from first", "--name nm-self-update",
		"-e NODE_MANAGER_PROJECT_DIR", "-e NODE_MANAGER_STATE_DIR", "old self-update-run upgrade",
	} {
		if !strings.Contains(args, part) {
			t.Error("missing helper option", part)
		}
	}
	for _, part := range []string{
		"private-value", "NODE_MANAGER_NODE_KEY", "NODE_MANAGER_DEPLOYER_KEY", "NODE_MANAGER_SOME_TOKEN",
		"NODE_MANAGER_PASSWORD", "NODE_MANAGER_SECRET", "-e PATH", "-e HOME",
	} {
		if strings.Contains(args, part) {
			t.Error("unexpected helper option", part)
		}
	}
}

const handoverCommands = `
cd "$NODE_MANAGER_PROJECT_DIR"
case "$*" in
 'inspect --type container nm-self-update')
   case "$MODE" in
    running) echo '[{"State":{"Running":true}}]' ;;
    stopped) echo '[{"State":{"Running":false}}]' ;;
    *) echo 'No such container' >&2; exit 1 ;;
   esac ;;
 'inspect '*) if test "$MODE" = absent; then echo 'No such container' >&2; exit 1; fi; cat current ;;
 'compose '*' config -q') if test "$MODE" = invalid; then echo 'required setting missing' >&2; exit 1; fi ;;
 'compose '*' config --images '*) echo "repo:$IMAGE_TAG" ;;
 'compose '*' pull '*) if test "$MODE" = unavailable; then echo 'unavailable' >&2; exit 1; fi ;;
 'image inspect '*'Config.Labels'*) echo '{"io.logos.compose-bundle":"1"}' ;;
 'image inspect '*)
    case "$MODE" in
      unchanged) echo old ;;
      missing-image) echo 'No such image' >&2; exit 1 ;;
      *) echo new ;;
    esac ;;
 'pull '*) if test "$MODE" = download; then echo 'unavailable' >&2; exit 1; fi ;;
 'create '*|'rm '*) ;;
 'cp '*)
    if test "$MODE" = fallback; then echo 'Could not find the file /compose/worker.yml in container' >&2; exit 1; fi
    cat bundle > "$3" ;;
 'run '*)
    for id in "$@"; do :; done
    grep -q '"phase": "handed_over"' "state/self-update/$id.json"
    if test "$MODE" = refused; then echo 'helper unavailable' >&2; exit 1; fi ;;
 *) exit 2 ;;
esac`

func handoverFixture(t *testing.T, mode string) (workerFixture, change) {
	t.Helper()
	f := selfFixture(t, handoverCommands)
	t.Setenv("MODE", mode)
	f.put(t, "old.yml", "services: {}\n")
	f.put(t, "bundle", "services: {}\n")
	manager := containerInfo{ID: "first", Image: "old"}
	manager.Config.Image = "repo:latest"
	manager.State.Running = true
	labels := map[string]string{projectLabel: f.engine.project, serviceLabel: f.engine.service, composeLabel: filepath.Join(f.root, "old.yml")}
	manager.Config.Labels = labels
	switch mode {
	case "project":
		labels[projectLabel] = "other"
	case "service":
		labels[serviceLabel] = "other"
	case "unlabelled":
		manager.Config.Labels = nil
	case "host":
		manager.ID = "other"
	case "unnamed":
		manager.Config.Image = "sha256:0123"
	case "multiple":
		labels[composeLabel] += "," + labels[composeLabel]
	case "no-label":
		delete(labels, composeLabel)
	case "missing-path":
		labels[composeLabel] = filepath.Join(f.root, "missing.yml")
	case "whitespace":
		labels[composeLabel] = " , " + labels[composeLabel] + " , "
	case "missing-file":
		f.engine.file = filepath.Join(f.root, "absent.yml")
	case "directory":
		f.engine.file = f.root
	case "bundle", "download", "invalid", "fallback":
		f.bundled(t, true)
	}
	raw, err := json.Marshal([]containerInfo{manager})
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, "current", string(raw))
	c := selfRecord("upgrade", "queued")
	saveUpdate(t, c)
	return f, c
}

func TestSelfUpdateEligibility(t *testing.T) {
	for _, tc := range []struct{ mode, reason string }{
		{"absent", "no container"}, {"host", "cannot replace"}, {"project", "not made by Compose"},
		{"service", "not made by Compose"}, {"unlabelled", "nothing and nothing"}, {"unnamed", "image ID"},
		{"missing-file", "compose file of the manager does not exist"}, {"directory", "compose file of the manager does not exist"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, c := handoverFixture(t, tc.mode)
			if err := handOver(t.Context(), f.engine, c, "first"); err != nil {
				t.Fatal(err)
			}
			r := storedUpdate(t, c)
			note := r.stringValue("message")
			if r["outcome"] != "failed" || r["failure"] != "not_eligible" ||
				!strings.Contains(note, tc.reason) || !strings.HasSuffix(note, "Nothing on the host was touched.") {
				t.Error("wrong reason", r["message"])
			}
			if trace := f.read(t, "trace"); strings.Contains(trace, " pull ") || strings.Contains(trace, "run -d") {
				t.Fatal("prepared a replacement for an ineligible manager")
			}
		})
	}
}

func TestSelfUpdateHandover(t *testing.T) {
	for _, mode := range []string{"bundle", "fallback", "stopped", "multiple", "missing-path", "no-label", "whitespace"} {
		t.Run(mode, func(t *testing.T) {
			f, c := handoverFixture(t, mode)
			if err := handOver(t.Context(), f.engine, c, "first"); err != nil {
				t.Fatal(err)
			}
			r := storedUpdate(t, c)
			if r["phase"] != "handed_over" || r["handed_over_at"] == nil ||
				r["previous_image_id"] != "old" || r["target_image_id"] != "new" ||
				r["previous_container_id"] != "first" || r["target_image_ref"] != "repo:v2" {
				t.Fatal("incomplete handover", r["message"])
			}
			rollback := filepath.Join(f.root, "old.yml")
			if mode == "multiple" || mode == "missing-path" || mode == "no-label" {
				rollback = ""
			}
			if r["rollback_compose_file"] != rollback {
				t.Error("wrong rollback file")
			}
			trace := f.read(t, "trace")
			pull := strings.Index(trace, " pull "+f.engine.service)
			if pull < 0 || !strings.Contains(trace, "old self-update-run upgrade") || strings.Contains(trace, " up ") {
				t.Fatal("unexpected swap or missing helper")
			}
			switch mode {
			case "bundle":
				check := strings.Index(trace, " config -q")
				hash := fmt.Sprintf("%x", sha256.Sum256([]byte("services: {}\n")))
				path := filepath.Join(stateDirectory(), "compose", "self-upgrade", "worker.yml")
				if !strings.Contains(fmt.Sprint(r["events"]), "using the compose file worker.yml of tag v2") {
					t.Error("missing bundle selection event")
				}
				if check < 0 || check > pull || r["compose_file"] != path || r["compose_sha256"] != hash || !strings.Contains(trace, "-f "+path+" ") {
					t.Error("wrong bundle or validation order")
				}
			case "fallback":
				if !strings.Contains(fmt.Sprint(r["events"]), "carries no compose file") {
					t.Error("missing fallback event")
				}
				if r["compose_file"] != "" || !strings.Contains(trace, "-f "+f.engine.file+" ") {
					t.Error("missing host fallback")
				}
			case "stopped":
				remove := strings.Index(trace, "rm -f nm-self-update")
				if remove < 0 || remove > strings.Index(trace, "run -d") {
					t.Error("old helper not removed first")
				}
			}
		})
	}
}

func TestSelfUpdateBeforeSwap(t *testing.T) {
	for _, tc := range []struct{ mode, outcome, failure, reason string }{
		{"unchanged", "unchanged", "", "already runs"},
		{"unavailable", "failed", "pull_failed", "manager was not touched"},
		{"missing-image", "failed", "pull_failed", "manager was not touched"},
		{"invalid", "failed", "pull_failed", "required setting missing"},
		{"download", "failed", "pull_failed", "could not be downloaded"},
		{"refused", "failed", "helper_failed", "helper could not be started"},
		{"running", "failed", "helper_failed", "another helper is running"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, c := handoverFixture(t, tc.mode)
			if err := handOver(t.Context(), f.engine, c, "first"); err != nil {
				t.Fatal(err)
			}
			assertRecord(t, c.directory, "upgrade", tc.outcome, tc.failure)
			r := storedUpdate(t, c)
			if tc.mode == "refused" && !strings.HasSuffix(r.stringValue("message"), "The manager was not touched.") {
				t.Error("missing assurance after helper start failed")
			}
			if tc.mode == "download" && !strings.HasSuffix(r.stringValue("message"), "Nothing on the host was touched.") {
				t.Error("missing assurance after download failed")
			}
			if !strings.Contains(r.stringValue("message"), tc.reason) || r["compose_file"] != "" {
				t.Error("wrong failure reason or selected file", r["message"])
			}
			trace := f.read(t, "trace")
			if strings.Contains(trace, " up ") || tc.mode != "refused" && strings.Contains(trace, "run -d") {
				t.Error("unexpected helper or swap")
			}
			if (tc.mode == "invalid" || tc.mode == "download") && strings.Contains(trace, " pull "+f.engine.service) {
				t.Error("pulled service after failed bundle")
			}
			if tc.mode == "running" && strings.Contains(trace, "rm -f nm-self-update") {
				t.Fatal("removed running helper")
			}
		})
	}
}

func TestSelfUpdateStopLeavesQueuedOrderIntact(t *testing.T) {
	f, c := handoverFixture(t, "stopped")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := handOver(ctx, f.engine, c, "first"); !errors.Is(err, context.Canceled) || storedUpdate(t, c)["phase"] != "queued" {
		t.Fatal("cancelled inspection ended the queued update")
	}
}

func TestSelfUpdateWaitsAndCoalesces(t *testing.T) {
	f, c := handoverFixture(t, "stopped")
	later := selfRecord("next", "queued")
	later.Record["requested_at"] = "2099-01-01T00:00:00Z"
	later.Record["tag"] = "v3"
	saveUpdate(t, later)
	if busy, err := processSelfUpdates(t.Context(), true); err != nil || busy || storedUpdate(t, c)["phase"] != "queued" {
		t.Fatal("ignored pending deployment", err)
	}
	if busy, err := processSelfUpdates(t.Context(), false); err != nil || busy || storedUpdate(t, c)["outcome"] != "unchanged" {
		t.Fatal("did not skip superseded update", err)
	}
	if f.read(t, "trace") != "" || storedUpdate(t, later)["phase"] != "queued" {
		t.Fatal("touched manager before newest request")
	}
	if err := handOver(t.Context(), f.engine, later, "first"); err != nil {
		t.Fatal(err)
	}
	trace := f.read(t, "trace")
	if strings.Count(trace, " pull ") != 1 || !strings.Contains(trace, " pull "+f.engine.service+"|v3") || storedUpdate(t, later)["phase"] != "handed_over" {
		t.Fatal("did not hand over only the newest request")
	}
}

func TestSelfUpdateStartupMode(t *testing.T) {
	f := selfFixture(t, "exit 1")
	t.Setenv("NODE_MANAGER_LOG_LEVEL", "info")
	t.Setenv("NODE_MANAGER_DRAIN_ENABLED", "false")
	var output bytes.Buffer
	before := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(before)
	for _, tc := range []struct{ value, description string }{{"false", "only on request"}, {"true", "after each deployment"}} {
		f.put(t, ".env", "NODE_MANAGER_SELF_UPDATE="+tc.value)
		output.Reset()
		logStartup(configuredEngine(false))
		if !strings.Contains(output.String(), tc.description) {
			t.Errorf("missing startup mode %q", tc.description)
		}
	}
}

func TestSelfUpdateManagerFailureBudget(t *testing.T) {
	f, c := handoverFixture(t, "stopped")
	for attempt := 1; attempt <= 3; attempt++ {
		c.Record = storedUpdate(t, c)
		if err := recordHandoverError(c, errors.New("state unavailable")); err != nil {
			t.Fatal(err)
		}
		r := storedUpdate(t, c)
		if attempt < 3 && (r["phase"] != "queued" || r["attempts"] != float64(attempt)) {
			t.Fatal("lost retry state")
		}
	}
	assertRecord(t, c.directory, "upgrade", "failed", "internal_error")
	if !strings.Contains(storedUpdate(t, c).stringValue("message"), "the manager failed 3 times: state unavailable") || f.read(t, "trace") != "" {
		t.Error("wrong exhaustion diagnostic or unexpected launch")
	}
}

func TestSelfUpdateRefusesCachedTagAfterPullFailure(t *testing.T) {
	for _, tag := range []string{"v9", "latest"} {
		t.Run(tag, func(t *testing.T) {
			// The current manager runs repo:latest. Neither that image nor a local
			// copy of the requested tag can substitute for a successful pull.
			f, c := handoverFixture(t, "unavailable")
			c.Record["tag"] = tag
			saveUpdate(t, c)
			if err := handOver(t.Context(), f.engine, c, "first"); err != nil {
				t.Fatal(err)
			}
			assertRecord(t, c.directory, "upgrade", "failed", "pull_failed")
			trace := f.read(t, "trace")
			if !strings.Contains(trace, " pull "+f.engine.service+"|"+tag) ||
				strings.Contains(trace, "image inspect") || strings.Contains(trace, "run -d") {
				t.Fatal("used cached image after failed pull")
			}
		})
	}
}
