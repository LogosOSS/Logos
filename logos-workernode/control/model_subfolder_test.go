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

func TestProbeConversionAndServingShareSelectedCheckpoint(t *testing.T) {
	e, c := newTestLaneEngine(t)
	root := t.TempDir()
	t.Setenv("LOGOS_WORKER_CACHE_ROOT", root)
	t.Setenv("HF_HUB_CACHE", filepath.Join(root, "hub"))
	t.Setenv("HF_HUB_OFFLINE", "1")
	t.Setenv("LOGOS_STATE_DIR", root)
	dir := cacheModelDir(os.Getenv("HF_HUB_CACHE"), c.Model)
	pin := strings.Repeat("a", 40)
	const folder = "formats/bf16"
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
	converter := "#!/bin/sh\nset -eu\ntest \"$3\" = \"$EXPECTED_PATH\"\nprintf fixture > \"$7/model.safetensors\"\n"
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
