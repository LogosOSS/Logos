package worker

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

const reviewedCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const updatedCommit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func modelArgs(name string, args ...string) ConfigEntry {
	entry := ConfigEntry{Model: name, Capability: map[string]any{}, Overrides: map[string]any{}}
	if len(args) != 0 {
		entry.Overrides["extra_args"] = args
	}
	return entry
}

func approvedEntry(name, commit string) ConfigEntry {
	return modelArgs(name, "--trust_remote_code", "--revision", commit, "--code_revision="+commit)
}

func TestRemoteCodePinIsLocalToEachSourceAndMatchesTheLastOption(t *testing.T) {
	valid := approvedEntry("demo", reviewedCommit)
	mixed := valid
	mixed.Capability = map[string]any{"extra_args": []any{trustFlag, "--revision=" + updatedCommit}}
	if !valid.allowsRemoteCode() || valid.pinnedCommit() != reviewedCommit || len(valid.pinErrors()) != 0 {
		t.Fatal(valid)
	}
	if got := mixed.pinErrors(); len(got) != 1 || !strings.Contains(got[0], codeRevisionFlag) || mixed.pinnedCommit() != "" {
		t.Fatal(got)
	}
	cases := []ConfigEntry{
		modelArgs("demo", trustFlag),
		modelArgs("demo", trustFlag, "--revision=main"),
		modelArgs("demo", "--trust_remote_code=true", "--revision="+reviewedCommit, "--code-revision="+reviewedCommit),
		modelArgs("demo", trustFlag, "--revision="+reviewedCommit, "--code-revision="+reviewedCommit, "--revision"),
		modelArgs("demo", trustFlag, "--revision="+reviewedCommit, "--code_revision="+updatedCommit),
		modelArgs("demo", trustFlag, "--revision="+reviewedCommit, "--code-revision", reviewedCommit, "--revision", "moving"),
		{Model: "demo", Capability: map[string]any{"extra_args": []any{"--trust-remote_code"}}, Overrides: map[string]any{"extra_args": []string{"--revision=" + reviewedCommit, "--code-revision=" + reviewedCommit}}},
	}
	for _, entry := range cases {
		if entry.pinnedCommit() != "" || len(entry.pinErrors()) == 0 {
			t.Errorf("accepted %+v", entry)
		}
	}
	for _, arg := range []string{"--trust-remote-code", "--trust_remote_code", "--trust_remote-code=true"} {
		raw, _ := json.Marshal([]string{arg})
		if problem := extraArgsProblem(raw); !strings.Contains(problem, "per model only") {
			t.Error(arg, problem)
		}
	}
}

func TestRemoteCodeInheritancePreservesEffectiveFlagsAndRespectsExplicitPins(t *testing.T) {
	original := modelArgs("demo", "--masked")
	original.Capability["extra_args"] = []string{"--revision=main", "--dtype", "auto", "--code-revision", "old"}
	plan := ConfigPlan{submitted: []ConfigEntry{original, modelArgs("other")}}
	peers := []RemoteEntry{{Provider: 7, ConfigEntry: approvedEntry("demo", reviewedCommit)}}
	carried := plan.carry(peers)
	args := extraArgs(carried[0].Overrides)
	if !slices.Equal(args, []string{"--dtype", "auto", trustFlag, "--revision=" + reviewedCommit, "--code-revision=" + reviewedCommit}) || carried[0].Capability["extra_args"] != nil || carried[1].allowsRemoteCode() {
		t.Fatal(carried)
	}
	if original.Capability["extra_args"] == nil || original.allowsRemoteCode() {
		t.Fatal("validation mutated submitted arguments")
	}
	independent := modelArgs("demo", "--revision="+updatedCommit)
	if _, changed := modelArgs("demo", "--trust-remote-code=false").approve(reviewedCommit, ""); changed {
		t.Fatal("an invalid boolean option cannot inherit trust")
	}
	if _, changed := independent.approve(reviewedCommit, ""); changed {
		t.Fatal("overrode a separate revision")
	}
	plan.Entries = []ConfigEntry{approvedEntry("demo", updatedCommit)}
	plan.withdrawn = map[string]string{"demo": reviewedCommit}
	peers = append(peers, RemoteEntry{Provider: 9, ConfigEntry: approvedEntry("demo", strings.Repeat("c", 40))})
	changed := plan.spread(peers)
	if len(changed) != 1 || changed[0].Provider != 7 || changed[0].pinnedCommit() != updatedCommit {
		t.Fatal(changed)
	}
	plan.Entries = []ConfigEntry{modelArgs("demo")}
	changed = plan.spread(peers)
	if len(changed) != 1 || changed[0].allowsRemoteCode() || optionValue(extraArgs(changed[0].Overrides), revisionFlag) != reviewedCommit {
		t.Fatal(changed)
	}
}

func TestRemoteCodeUnpinnedWithdrawalResolvesOnlyAffectedWorkers(t *testing.T) {
	legacy := modelArgs("demo", trustFlag, "--dtype=auto")
	raw, err := json.Marshal([]ConfigEntry{legacy})
	if err != nil {
		t.Fatal(err)
	}
	plan, issues, err := newConfigPlan(NodeConfig{Entries: raw}, []ConfigEntry{modelArgs("demo", "--dtype=auto")})
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	peers := []RemoteEntry{
		{Provider: 2, ConfigEntry: legacy},
		{Provider: 3, ConfigEntry: approvedEntry("demo", reviewedCommit)},
	}
	plan.Entries = plan.carry(peers)
	changes := plan.spread(peers)
	if plan.Entries[0].allowsRemoteCode() || len(changes) != 1 || changes[0].Provider != 2 ||
		!slices.Equal(extraArgs(changes[0].Overrides), []string{"--dtype=auto"}) {
		t.Fatal(plan.Entries, changes)
	}
	var effects ConfigEffects
	if err := plan.applyApprovals(t.Context(), nil, 1, changes, &effects); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(effects.resolve, []coldKey{{1, "demo"}, {2, "demo"}}) || len(effects.profiles) != 0 {
		t.Fatal(effects)
	}
}

func TestRemoteCodeLegacyArgumentsAreRecheckedWhenEdited(t *testing.T) {
	legacy := modelArgs("demo", trustFlag)
	raw, _ := json.Marshal([]ConfigEntry{legacy})
	stored := NodeConfig{Entries: raw}
	if _, issues, err := newConfigPlan(stored, []ConfigEntry{legacy, modelArgs("other")}); err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	if _, issues, err := newConfigPlan(stored, []ConfigEntry{modelArgs("demo", trustFlag, "--new")}); err != nil || len(issues) != 1 || !strings.HasPrefix(issues[0], "demo: extra_args: ") {
		t.Fatal(issues, err)
	}
}

func TestRemoteCodeValidationSkipsOnlyUnchangedInvalidEntries(t *testing.T) {
	stored := NodeConfig{Entries: json.RawMessage(`[
		{"model_name":"review","overrides":{"extra_args":["--trust-remote-code"]}},
		{"model_name":"pending","capability":{"extra_args":["--trust_remote_code"]}},
		{"model_name":"edited","overrides":{"extra_args":["--trust-remote-code"]}},
		{"model_name":"valid"}
	]`)}
	var entries []ConfigEntry
	if err := json.Unmarshal(stored.Entries, &entries); err != nil {
		t.Fatal(err)
	}
	entries[0] = approvedEntry("review", reviewedCommit)
	entries[2].Overrides["dtype"] = "auto"
	entries = append(entries, modelArgs("added"))
	plan, issues, err := newConfigPlan(stored, entries)
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	plan.Entries = plan.carry(nil)
	got := modelList(plan.validationEntries(plan.Entries))
	if !slices.Equal(got, []string{"review", "edited", "valid", "added"}) {
		t.Fatal(got)
	}
	if len(plan.Entries) != 5 || plan.Entries[1].Model != "pending" || !plan.Entries[1].allowsRemoteCode() {
		t.Fatal("validation mutated the full configuration", plan.Entries)
	}
}

func TestRemoteCodeNoticeDoesNotBlockStatusAndRetriesIdenticalSample(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	r := NewRegistry(time.Minute)
	r.Profiles = retryProfiles{}
	s := &session{Snapshot: Snapshot{Provider: 7}, life: ctx}
	r.sessions[7] = s
	sends := make(chan int64, 4)
	replies := make(chan bool, 4)
	r.AnnounceRemoteCode = func(ctx context.Context, id int64, model string, rev int64) bool {
		if id != 7 || model != "demo" {
			t.Errorf("%d %s", id, model)
		}
		sends <- rev
		select {
		case ok := <-replies:
			return ok
		case <-ctx.Done():
			return false
		}
	}
	f := Frame{Type: "status", Runtime: map[string]json.RawMessage{"model_profiles": json.RawMessage(`{"demo":{"sync_revision":8,"calibration_unsupported":true,"calibration_unsupported_reason":"requires-trust-remote-code"},"other":{"calibration_unsupported":true,"calibration_unsupported_reason":"memory"}}`)}}
	report := func(f Frame) {
		t.Helper()
		if err := r.syncReported(s, f); err != nil {
			t.Fatal(err)
		}
	}
	receive := func() {
		t.Helper()
		select {
		case n := <-sends:
			if n != 8 {
				t.Fatal(n)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	report(f)
	receive()
	r.forgetProfileDigest(7)
	report(f)
	replies <- false
	for {
		r.mu.Lock()
		ready := s.profileDigest == [32]byte{}
		r.mu.Unlock()
		if ready {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	report(f)
	receive()
	replies <- true
	report(f)
	report(Frame{Type: "status", Runtime: map[string]json.RawMessage{"model_profiles": json.RawMessage(`{"demo":{"sync_revision":9}}`)}})
	report(f)
	receive()
	replies <- true
	if len(sends) != 0 {
		t.Fatal("duplicate announcement")
	}
}

func TestRemoteCodeValidationIdentifiesModelAndSettingBeforeWorkerDispatch(t *testing.T) {
	call := operatorRequest(t.Context(), Operations{Registry: NewRegistry(time.Minute), Store: &operatorFixture{}, Secret: "ops"})
	w := call("node_config/replace", `{"provider_id":7,"expected_revision":2,"entries":[{"model_name":"demo","overrides":{"extra_args":["--trust_remote_code","--revision=main"]}}]}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"model":"demo"`) || !strings.Contains(w.Body.String(), `"key":"extra_args"`) {
		t.Fatal(w.Code, w.Body)
	}
	w = call("node_settings/replace", `{"provider_id":7,"expected_revision":0,"settings":{"global_extra_args":["--trust-remote-code"]}}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"key":"global_extra_args"`) {
		t.Fatal(w.Code, w.Body)
	}
}
