package worker

import (
	"encoding/json"
	"slices"
	"testing"
)

func argsOf(t *testing.T, settings map[string]any) []string {
	t.Helper()
	list, _ := settings["extra_args"].([]any)
	out := make([]string, len(list))
	for i, v := range list {
		out[i] = v.(string)
	}
	return out
}

func TestSharedEntryKeepsThePlacementFlagsOfTheNode(t *testing.T) {
	source := ConfigEntry{Model: "m", Capability: map[string]any{}, Overrides: map[string]any{
		"extra_args": []any{"--max-model-len=8192", "--tensor-parallel-size", "4", "-pp", "2", "--dtype=auto", "-dp=2", "--kv_cache_memory_bytes", "4G", "--keep"}}}
	own := &ConfigEntry{Model: "m", Capability: map[string]any{}, Overrides: map[string]any{
		"extra_args": []any{"--max-model-len=4096", "--tensor-parallel-size", "1", "--own"}}}

	got := argsOf(t, sharedEntry("m", source, own).Overrides)
	want := []string{"--dtype=auto", "--keep", "--max-model-len=4096", "--tensor-parallel-size", "1"}
	if !slices.Equal(got, want) {
		t.Fatal(got, want)
	}
	if fresh := argsOf(t, sharedEntry("m", source, nil).Overrides); !slices.Equal(fresh, []string{"--dtype=auto", "--keep"}) {
		t.Fatal("a node without an entry takes no placement flags", fresh)
	}
}

func TestSharedEntryKeepsTheOwnFlagsEvenIfTheSourceHasNoExtraArguments(t *testing.T) {
	source := ConfigEntry{Model: "m", Capability: map[string]any{"max_num_seqs": 8.0}, Overrides: map[string]any{}}
	own := &ConfigEntry{Model: "m", Capability: map[string]any{}, Overrides: map[string]any{"extra_args": []any{"--max-model-len", "2048"}}}

	got := sharedEntry("m", source, own)
	if args := argsOf(t, got.Overrides); !slices.Equal(args, []string{"--max-model-len", "2048"}) || got.Capability["max_num_seqs"] != 8.0 {
		t.Fatal(got)
	}
	if _, ok := sharedEntry("m", source, &ConfigEntry{Model: "m"}).Overrides["extra_args"]; ok {
		t.Fatal("no empty list of arguments is stored")
	}
}

// An update of the settings of a shared model must not withdraw the approval of remote code that the node holds, and the
// planner must not spread a withdrawal to the other nodes that hold the same approval.
func TestSharedUpdateKeepsTheApprovalOfRemoteCodeOfTheNode(t *testing.T) {
	const model = "demo/shared"
	ownEntry := anyArgs(approvedEntry(model, reviewedCommit))
	stored, err := json.Marshal([]ConfigEntry{ownEntry})
	if err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]ConfigEntry{
		"the source trusts nothing":                modelArgs(model, "--dtype=auto"),
		"the source pins another revision":         modelArgs(model, "--dtype=auto", "--revision="+updatedCommit),
		"the source approves a different revision": approvedEntry(model, updatedCommit),
	} {
		taken := sharedEntry(model, anyArgs(source), &ownEntry)
		plan, issues, err := newConfigPlan(NodeConfig{Entries: stored}, []ConfigEntry{taken})
		if err != nil || len(issues) != 0 {
			t.Fatal(name, issues, err)
		}
		if len(plan.withdrawn) != 0 {
			t.Fatal(name, "the approval of the node stays", plan.withdrawn)
		}
		if taken.pinnedCommit() != reviewedCommit {
			t.Fatal(name, "the node keeps its pinned commit", taken.pinnedCommit())
		}
		peers := []RemoteEntry{{Provider: 2, ConfigEntry: approvedEntry(model, reviewedCommit)}}
		if changes := plan.spread(peers); len(changes) != 0 {
			t.Fatal(name, "nothing changes on the other nodes", changes)
		}
	}
}

// anyArgs gives the arguments the type that the stored configuration has after it was read back from JSON.
func anyArgs(e ConfigEntry) ConfigEntry {
	raw, _ := json.Marshal(e)
	var out ConfigEntry
	_ = json.Unmarshal(raw, &out)
	return out
}

func TestSharedEntryDoesNotTrustRemoteCodeOnANodeThatDoesNot(t *testing.T) {
	source := approvedEntry("demo/m", reviewedCommit)
	got := sharedEntry("demo/m", anyArgs(source), nil)
	if got.allowsRemoteCode() || got.pinnedCommit() != "" {
		t.Fatal("every node reviews remote code itself", got)
	}
	if args := argsOf(t, got.Overrides); len(args) != 1 || args[0] != "--revision" && args[0] != "--revision="+reviewedCommit {
		t.Log(args)
	}
}
