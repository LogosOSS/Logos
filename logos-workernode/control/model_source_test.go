package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"logos.local/worker/settings"
)

func TestModelSourceRequiresAnApprovalForTheLoadedCommit(t *testing.T) {
	e, c := newTestLaneEngine(t)
	e.cfg.Logos.Enabled = true
	pin := strings.Repeat("a", 40)
	next := strings.Repeat("b", 40)
	approved := []string{"--trust-remote-code", "--revision", pin, "--code-revision=" + pin}
	entry := settings.ModelEntry{Name: c.Model, Overrides: map[string]any{"extra_args": approved}}
	e.cfg.Entries = []settings.ModelEntry{entry}
	for _, args := range [][]string{
		{"--trust-remote-code"},
		{"--trust_remote_code", "--revision=main", "--code_revision=main"},
		{"--trust-remote-code", "--revision=" + pin},
		{"--trust-remote-code", "--revision=" + pin, "--code_revision=" + next},
		{"--trust-remote-code", "--revision=" + next, "--code-revision=" + next},
		{"--trust_remote_code=true"},
		{"--trust-remote"},
		append(approved, "--revision=main"),
		append(approved, "--rev=main"),
		append(approved, "--code_rev=main"),
	} {
		c.Engine.Args = args
		if _, err := e.prepareShards(t.Context(), c, true); err == nil {
			t.Fatalf("conversion accepted unapproved arguments %v", args)
		}
		if _, err := e.add(t.Context(), c, false); err == nil {
			t.Fatalf("lane accepted unapproved arguments %v", args)
		}
	}
	mixed := []string{"--revision=main", "--trust_remote_code", "--revision=" + pin, "--code_revision", pin}
	if source, err := e.modelSourceLocked(c.Model, mixed); err != nil || !source.approved() {
		t.Fatal(source, err)
	}
	if _, ok := nodeSetting("global_extra_args", mixed); ok {
		t.Fatal("accepted a worker-wide grant")
	}
	e.cfg.Entries = nil
	if _, err := e.modelSourceLocked(c.Model, approved); err == nil {
		t.Fatal("replayed a revoked grant")
	}
}

func TestRemoteCodeProbeWaitsForPerModelApproval(t *testing.T) {
	t.Setenv("LOGOS_STATE_DIR", t.TempDir())
	t.Setenv("HF_HUB_OFFLINE", "1")
	e := newLaneEngine(settings.Defaults())
	e.gpu = simulatedInventory(t)
	const name = "fixture/custom"
	e.cfg.Logos.Configured = []string{name}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &activeCalibration{cancel: cancel, done: make(chan struct{})}
	e.calSession, e.calibrating = s, true
	probes := 0
	e.calibrate(ctx, s, func(_ context.Context, plan map[string]any, _ int, _ bool, _ string) (probeMeasurement, error) {
		probes++
		if plan["extra_args"] != nil {
			t.Fatal("injected arguments", plan["extra_args"])
		}
		return probeMeasurement{Result: map[string]any{
			"success": false, "unsupported_reason": requiresRemoteCode,
			"error": "unsupported model (requires-trust-remote-code): contains custom code",
		}}, nil
	})
	row := e.runtimeProfilesLocked()[name].(map[string]any)
	if probes != 1 || row["sync_revision"] != 0 || row["calibration_unsupported"] != true || row["calibration_unsupported_reason"] != requiresRemoteCode {
		t.Fatal(probes, row)
	}
	pin := strings.Repeat("a", 40)
	args := []string{"--trust_remote_code", "--revision=" + pin, "--code-revision=" + pin}
	e.cfg.Engines.VLLM.Args = args
	if e.needsProbeLocked(name, s) {
		t.Fatal("worker-wide arguments cleared the verdict")
	}
	e.cfg.Engines.VLLM.Args = nil
	e.cfg.Entries = []settings.ModelEntry{{Name: name, Overrides: map[string]any{"extra_args": args}}}
	if !e.needsProbeLocked(name, s) || e.profiles[name]["calibration_unsupported"] != false || e.profiles[name]["calibration_unsupported_reason"] != nil {
		t.Fatal("approved model remains blocked", e.profiles[name])
	}
	e.profiles[name]["calibration_unsupported"] = true
	e.profiles[name]["calibration_unsupported_reason"] = "insufficient-vram-for-weights"
	if e.needsProbeLocked(name, s) {
		t.Fatal("approval cleared an unrelated verdict")
	}
}

func TestCheckpointDirectoryUsesBothRevisions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		path string
	}{
		{nil, "cache/tp2"},
		{[]string{"--revision", "branch/name", "--code_revision=other"}, "cache/rev-branch_name-code-other/tp2"},
		{[]string{"--code-revision=version"}, "cache/rev-default-code-version/tp2"},
	} {
		if got := parseModelSource(tc.args).shardDirectory("cache", 2); got != filepath.FromSlash(tc.path) {
			t.Fatal(got)
		}
	}
}
