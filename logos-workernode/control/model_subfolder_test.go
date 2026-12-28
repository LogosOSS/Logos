package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestSubfolderIsOneRelativePerModelArgument(t *testing.T) {
	for _, args := range [][]string{
		{"--hf-subfolder"}, {"--hf-subfolder="}, {"--hf-subfolder", "--revision=main"},
		{"--hf-subfolder=/tmp"}, {"--hf-subfolder=../bf16"}, {"--hf-subfolder=weights/../bf16"},
		{"--hf-subfolder=weights//bf16"}, {"--hf-subfolder=./bf16"}, {"--hf-subfolder=a%2fb"},
		{"--hf-subfolder=bf16", "--hf_subfolder", "fp8"},
	} {
		entry := map[string]any{"model_name": "org/model", "overrides": map[string]any{"extra_args": args}}
		if problems := validateNodeEntries([]any{entry}); len(problems) == 0 || !strings.Contains(problems[0], "--hf-subfolder") {
			t.Errorf("expected a subfolder error for %q, got %v", args, problems)
		}
	}
	if _, ok := nodeSetting("global_extra_args", []string{"--hf-subfolder=bf16"}); ok {
		t.Fatal("accepted a global subfolder")
	}
	e, c := newTestLaneEngine(t)
	e.cfg.Logos.Enabled = true
	pin := strings.Repeat("a", 40)
	pinned := []string{"--trust-remote-code", "--revision=" + pin, "--code-revision=" + pin}
	entry := settings.ModelEntry{Name: c.Model, Overrides: map[string]any{"extra_args": append(pinned, "--hf-subfolder=bf16")}}
	e.cfg.Entries = []settings.ModelEntry{entry}
	if _, err := e.modelSourceLocked(c.Model, append(pinned, "--hf_subfolder", "bf16")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{pinned, append(pinned, "--hf-subfolder=fp8")} {
		if _, err := e.modelSourceLocked(c.Model, args); err == nil {
			t.Fatalf("reused remote code approval for %q", args)
		}
	}
}

func installTestCheckpoint(t *testing.T, hub, model, pin, folder string) string {
	t.Helper()
	dir := cacheModelDir(hub, model)
	path := filepath.Join(dir, "snapshots", pin, folder)
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	files := map[string]int64{}
	for name, content := range map[string]string{"config.json": "{}", "model.safetensors": "tensor"} {
		if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		files[name] = int64(len(content))
	}
	if err := writeSubfolderManifest(dir, pin, folder, files); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbeConversionAndServingShareSelectedCheckpoint(t *testing.T) {
	e, c := newTestLaneEngine(t)
	root := t.TempDir()
	t.Setenv("LOGOS_WORKER_CACHE_ROOT", root)
	t.Setenv("HF_HUB_CACHE", filepath.Join(root, "hub"))
	t.Setenv("HF_HUB_OFFLINE", "1")
	t.Setenv("LOGOS_STATE_DIR", root)
	pin := strings.Repeat("a", 40)
	const folder = "formats/bf16"
	path := installTestCheckpoint(t, os.Getenv("HF_HUB_CACHE"), c.Model, pin, folder)

	pinned := []string{"--revision=" + pin, "--code-revision=" + pin, "--trust-remote-code"}
	c.Engine.Args = append(slices.Clone(pinned), "--hf-subfolder", folder)
	entry := settings.ModelEntry{Name: c.Model, Capability: map[string]any{"_model_path": "/untrusted"}, Overrides: map[string]any{"extra_args": c.Engine.Args}}
	e.cfg.Logos.Enabled = true
	e.cfg.Entries = []settings.ModelEntry{entry}
	plan := e.planLocked(c.Model)
	if plan["_model_path"] != nil {
		t.Fatal("a setting supplied a local checkpoint path")
	}
	run := e.budgetedProbe(func(_ context.Context, p map[string]any, _ int, _ bool, _ string) (probeMeasurement, error) {
		args, _ := textList(p["extra_args"])
		if p["_model_path"] != path || p["model"] != c.Model || !slices.Equal(args, pinned) {
			t.Fatal(p)
		}
		return probeMeasurement{Result: map[string]any{"success": true}}, nil
	}, nil, nil, nil)
	if m, err := run(t.Context(), plan, 0, false, root); err != nil || m.Result["success"] != true {
		t.Fatal(m, err)
	}
	if plan["_model_path"] != nil || parseModelSource(c.Engine.Args).subfolder != folder {
		t.Fatal("probe mutated the stored arguments")
	}
	launch := func(shards string) lane.Launch {
		t.Helper()
		cmd, err := c.Launch(e.cfg, 18080, nil, 0, "", shards)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Args = append(cmd.Args, "--tokenizer={model_path}/config.json")
		if err := expandModelPath(t.Context(), c, &cmd); err != nil {
			t.Fatal(err)
		}
		i := slices.Index(cmd.Args, "--served-model-name")
		if i < 0 || cmd.Args[i+1] != c.Model || slices.Contains(cmd.Args[i+1:], "--served-model-name") ||
			slices.Contains(cmd.Args, "--hf-subfolder") || !slices.Contains(cmd.Args, "--tokenizer="+filepath.Join(path, "config.json")) {
			t.Fatal(cmd.Args)
		}
		return cmd
	}
	if cmd := launch(""); cmd.Args[2] != path {
		t.Fatal(cmd.Args)
	}

	e.cfg.Engines.VLLM.Shard = true
	e.cfg.Engines.VLLM.ShardMinTP = 2
	c.Engine.TP = 2
	t.Setenv("EXPECTED_PATH", path)
	t.Setenv("HF_TOKEN", "worker-token")
	c.Engine.Env = map[string]string{"HF_ENDPOINT": "https://alternate.example.com"}
	converter := "#!/bin/sh\nset -eu\ntest -z \"$HF_TOKEN\"\ntest \"$3\" = \"$EXPECTED_PATH\"\nprintf fixture > \"$7/model.safetensors\"\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(c.Engine.Binary), "python"), []byte(converter), 0700); err != nil {
		t.Fatal(err)
	}
	shards, err := e.prepareShards(t.Context(), c, true)
	if err != nil || shards == "" {
		t.Fatal(shards, err)
	}
	if cmd := launch(shards); cmd.Args[2] != shards {
		t.Fatal(cmd.Args)
	}
	other := settings.ModelEntry{Name: c.Model, Overrides: map[string]any{"extra_args": append(pinned, "--hf-subfolder", "formats/fp8")}}
	hw := e.gpu.Snapshot()
	if calibrationKey(&e.cfg, entry, hw, "v1").Hash == calibrationKey(&e.cfg, other, hw, "v1").Hash {
		t.Fatal("calibration key shared between variants")
	}
	args, _ := textList(other.Overrides["extra_args"])
	c.Engine.Args = args
	e.cfg.Entries = []settings.ModelEntry{other}
	e.cfg.Engines.VLLM.ConvertOnSpawn = false
	if got, err := e.prepareShards(t.Context(), c, false); err != nil || got != "" {
		t.Fatal("reused converted weights across variants", got, err)
	}
	if _, err := e.prepareShards(t.Context(), c, true); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("conversion accepted a missing variant: %v", err)
	}
	if _, err := run(t.Context(), plan, 0, false, root); err == nil || !strings.Contains(err.Error(), "not approved") {
		t.Fatalf("calibration used a superseded approval: %v", err)
	}
}

func TestSelectingFolderOnConnectedModelQueuesDownloadAndRechecksSupport(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	entry := settings.ModelEntry{Name: "org/model"}
	e.applyConfigLocked([]settings.ModelEntry{entry}, 1, true)
	e.fetchingModel = entry.Name
	e.profiles[entry.Name] = map[string]any{"calibration_unsupported": true, "calibration_unsupported_reason": "insufficient-vram-for-weights"}
	entry.Overrides = map[string]any{"extra_args": []string{"--hf-subfolder=bf16"}}
	e.applyConfigLocked([]settings.ModelEntry{entry}, 2, false)
	if !slices.Equal(e.modelQueue, []string{entry.Name}) || !e.needsProbeLocked(entry.Name, &activeCalibration{}) {
		t.Fatal(e.modelQueue, e.profiles)
	}
	e.modelQueue = nil
	e.applyConfigLocked([]settings.ModelEntry{entry}, 3, false)
	if len(e.modelQueue) != 0 {
		t.Fatal("unchanged folder queued twice")
	}
}

func TestModelEndpointUsesOnlyItsOwnHubToken(t *testing.T) {
	t.Setenv("HF_TOKEN", "worker-token")
	t.Setenv("HF_ENDPOINT", "https://hub.example.com")
	e, c := newTestLaneEngine(t)
	c.Engine.Env = map[string]string{"HF_ENDPOINT": "https://alternate.example.com"}
	for _, token := range []string{"", "per-model-token"} {
		if token != "" {
			c.Engine.Env["HF_TOKEN"] = token
		}
		cmd, err := c.Launch(e.cfg, 18080, nil, 0, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Env["HF_TOKEN"] != token || hubEnvironment(c.Engine.Env)["HF_TOKEN"] != token {
			t.Fatal("Hub token selection differs between launch and metadata")
		}
	}
}

func TestProbeAndLaneUseRAMOnlyForTheSelectedSubfolder(t *testing.T) {
	for _, folder := range []string{"bf16", "fp8"} {
		t.Run(folder, func(t *testing.T) {
			e, c := newTestLaneEngine(t)
			disk, ram := t.TempDir(), t.TempDir()
			hub := filepath.Join(disk, "hub")
			t.Setenv("HF_HOME", disk)
			t.Setenv("HF_HUB_CACHE", hub)
			t.Setenv("HF_HUB_OFFLINE", "1")
			pin := strings.Repeat("a", 40)
			c.Engine.Args = []string{"--revision=" + pin, "--hf-subfolder=bf16"}
			expected := installTestCheckpoint(t, hub, c.Model, pin, "bf16")
			cached := installTestCheckpoint(t, filepath.Join(ram, "hub"), c.Model, pin, folder)
			e.ram = &workerRAMCache{home: ram, source: hub, entries: map[string]cacheEntry{c.Model: {revision: pin}}}
			probeHome := ""
			if folder == "bf16" {
				expected, probeHome, hub = cached, ram, filepath.Join(ram, "hub")
			}
			measure := func(_ context.Context, p map[string]any, _ int, _ bool, _ string) (probeMeasurement, error) {
				if p["_model_path"] != expected || p["_probe_hf_home"] != probeHome {
					t.Fatal(p)
				}
				return probeMeasurement{Result: map[string]any{"success": true}}, nil
			}
			run := e.budgetedProbe(measure, nil, func() map[string]any { return nil }, nil)
			plan := map[string]any{"model": c.Model, "extra_args": c.Engine.Args}
			if m, err := run(t.Context(), plan, 0, false, disk); err != nil || m.Result["success"] != true {
				t.Fatal(m, err)
			}
			if _, err := e.add(t.Context(), c, false); err != nil {
				t.Fatal(err)
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			cmd := e.lanes[c.LaneID()].process
			if cmd.Args[2] != expected || !slices.Contains(cmd.Env, "HF_HUB_CACHE="+hub) {
				t.Fatalf("lane used a different checkpoint or cache: %v", cmd.Args)
			}
		})
	}
}

func TestOfflineMissingSubfolderDefersProbeAndAllowsConvertedLaunch(t *testing.T) {
	e, c := newTestLaneEngine(t)
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	t.Setenv("HF_HUB_OFFLINE", "1")
	c.Engine.Args = []string{"--hf-subfolder=bf16"}
	run := e.budgetedProbe(func(context.Context, map[string]any, int, bool, string) (probeMeasurement, error) {
		t.Fatal("spawned a probe without weights")
		return probeMeasurement{}, nil
	}, nil, nil, nil)
	plan := map[string]any{"model": c.Model, "extra_args": c.Engine.Args, "tensor_parallel_size": 2}
	m, err := run(t.Context(), plan, 0, false, t.TempDir())
	if err != nil || m.Result["retryable_fatal_reason"] != "model-download" || m.Result["tensor_parallel_size"] != 2 {
		t.Fatal(m, err)
	}
	for _, sharded := range []string{"", t.TempDir()} {
		cmd, err := c.Launch(e.cfg, 18080, nil, 0, "", sharded)
		if err != nil {
			t.Fatal(err)
		}
		err = expandModelPath(t.Context(), c, &cmd)
		if sharded == "" {
			if err == nil || !strings.Contains(err.Error(), "offline") {
				t.Fatalf("missing checkpoint: %v", err)
			}
		} else if err != nil || cmd.Args[2] != sharded || slices.Contains(cmd.Args, c.Engine.Args[0]) {
			t.Fatal(cmd.Args, err)
		}
	}
}
