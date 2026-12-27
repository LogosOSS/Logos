package worker

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func newOperatorNode(t *testing.T, pg Postgres) int64 {
	t.Helper()
	var id int64
	if err := pg.DB.QueryRow(`INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id`, "worker-"+randomID()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.DB.Exec("DELETE FROM providers WHERE id=$1", id) })
	return id
}

func plannedConfig(t *testing.T, pg Postgres, id int64, entry ConfigEntry) ConfigPlan {
	t.Helper()
	stored, err := pg.Config(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	plan, issues, err := pg.PrepareConfig(t.Context(), id, stored, []ConfigEntry{entry})
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	return plan
}

func saveConfig(t *testing.T, pg Postgres, id int64, entry ConfigEntry) ConfigEffects {
	t.Helper()
	plan := plannedConfig(t, pg, id, entry)
	rev, ok, effects, err := pg.SaveConfig(t.Context(), id, plan.revision, nil, plan)
	if err != nil || !ok || rev != plan.revision+1 {
		t.Fatal(rev, ok, err)
	}
	return effects
}

func TestRemoteCodeReviewResolvesUnpinnedSettingsOnEveryUpdatedWorker(t *testing.T) {
	pg := Postgres{DB: operatorDB(t)}
	ctx := t.Context()
	a, b := newOperatorNode(t, pg), newOperatorNode(t, pg)
	model := "demo/" + randomID()
	for _, id := range []int64{a, b} {
		ok, _, err := pg.ImportConfig(ctx, id, []ConfigEntry{modelArgs(model, "--trust_remote_code")})
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	entries, err := pg.RemoteCodeEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, entry := range entries {
		if entry.Model == model {
			ids = append(ids, entry.ConfigID)
		}
	}
	if len(ids) != 2 || ids[0] <= 0 || ids[1] <= 0 || ids[0] == ids[1] {
		t.Fatal(ids)
	}
	effects := saveConfig(t, pg, a, approvedEntry(model, reviewedCommit))
	if !slices.Equal(effects.config, []int64{b}) || !slices.Equal(effects.resolve, []coldKey{{a, model}, {b, model}}) {
		t.Fatal(effects)
	}
}

func TestRemoteCodeReviewKeepsAnotherWorkersExplicitRevisionPending(t *testing.T) {
	const model = "demo/review"
	raw, err := json.Marshal([]ConfigEntry{modelArgs(model, trustFlag)})
	if err != nil {
		t.Fatal(err)
	}
	plan, issues, err := newConfigPlan(NodeConfig{Entries: raw}, []ConfigEntry{approvedEntry(model, reviewedCommit)})
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	peers := []RemoteEntry{
		{Provider: 2, ConfigEntry: modelArgs(model, trustFlag, "--revision="+updatedCommit)},
		{Provider: 3, ConfigEntry: modelArgs(model, trustFlag, "--revision="+reviewedCommit)},
	}
	plan.Entries = plan.carry(peers)
	changes := plan.spread(peers)
	if len(changes) != 1 || changes[0].Provider != 3 || changes[0].pinnedCommit() != reviewedCommit {
		t.Fatal(changes)
	}
}

func TestRemoteCodeReviewKeepsOtherPendingNoticeAndSettings(t *testing.T) {
	pg := Postgres{DB: operatorDB(t)}
	ctx := t.Context()
	id := newOperatorNode(t, pg)
	a, b := "demo/"+randomID(), "demo/"+randomID()
	legacy := []ConfigEntry{modelArgs(a, trustFlag), modelArgs(b, "--trust_remote_code", "--dtype=auto")}
	if ok, _, err := pg.ImportConfig(ctx, id, legacy); err != nil || !ok {
		t.Fatal(ok, err)
	}
	row := func() string {
		t.Helper()
		var raw string
		if err := pg.DB.QueryRowContext(ctx, `SELECT to_jsonb(c)::text FROM node_model_config c
            WHERE provider_id=$1 AND model_name=$2`, id, b).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := row()
	stored, err := pg.Config(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var entries []ConfigEntry
	if err := json.Unmarshal(stored.Entries, &entries); err != nil {
		t.Fatal(err)
	}
	entries[0] = approvedEntry(a, reviewedCommit)
	plan, issues, err := pg.PrepareConfig(ctx, id, stored, entries)
	if err != nil || len(issues) != 0 {
		t.Fatal(issues, err)
	}
	_, saved, effects, err := pg.SaveConfig(ctx, id, stored.Revision, nil, plan)
	if err != nil || !saved || !slices.Equal(effects.resolve, []coldKey{{id, a}}) {
		t.Fatal(err, saved, effects)
	}
	if after := row(); after != before {
		t.Fatal("review changed another model's settings, audit metadata or notice identity", before, after)
	}
}

func TestRemoteCodeSaveImportSpreadAndConcurrentWithdrawal(t *testing.T) {
	pg := Postgres{DB: operatorDB(t)}
	ctx := t.Context()
	a, b, c, d := newOperatorNode(t, pg), newOperatorNode(t, pg), newOperatorNode(t, pg), newOperatorNode(t, pg)
	model := "demo/" + randomID()
	saveConfig(t, pg, a, modelArgs(model))
	saveConfig(t, pg, b, modelArgs(model))
	for _, id := range []int64{a, b, c} {
		reason := remoteCodeReason
		if id == b {
			reason = "out-of-memory"
		}
		if _, err := pg.DB.ExecContext(ctx, `INSERT INTO model_profiles(provider_id,model_name,profile) VALUES ($1,$2,jsonb_build_object('calibration_unsupported',true,'calibration_unsupported_reason',$3::text))`, id, model, reason); err != nil {
			t.Fatal(err)
		}
	}
	unapproved := plannedConfig(t, pg, d, modelArgs(model))
	effects := saveConfig(t, pg, a, approvedEntry(model, reviewedCommit))
	if !slices.Equal(effects.config, []int64{b}) || !slices.Equal(effects.profiles, []int64{a}) {
		t.Fatal(effects)
	}
	if rev, saved, _, err := pg.SaveConfig(ctx, d, 0, nil, unapproved); err != nil || saved || rev != 0 {
		t.Fatal(rev, saved, err)
	}
	if ok, applied, err := pg.ImportConfig(ctx, c, []ConfigEntry{modelArgs(model)}); err != nil || !ok || !slices.Equal(applied.profiles, []int64{c}) {
		t.Fatal(ok, applied, err)
	}
	entries, err := pg.RemoteCodeEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, entry := range entries {
		if entry.Model == model && entry.pinnedCommit() == reviewedCommit {
			ids = append(ids, entry.Provider)
		}
	}
	if !slices.Equal(ids, []int64{a, b, c}) {
		t.Fatal(ids)
	}
	cfg, err := pg.Config(ctx, b)
	if err != nil || cfg.Revision != 2 {
		t.Fatal(cfg, err)
	}
	inherited := plannedConfig(t, pg, d, modelArgs(model))
	if inherited.Entries[0].pinnedCommit() != reviewedCommit {
		t.Fatal(inherited)
	}
	effects = saveConfig(t, pg, a, modelArgs(model))
	if !slices.Equal(effects.config, []int64{b, c}) || !slices.Contains(effects.resolve, coldKey{model: model}) {
		t.Fatal(effects)
	}
	if rev, saved, _, err := pg.SaveConfig(ctx, d, 0, nil, inherited); err != nil || saved || rev != 0 {
		t.Fatal(rev, saved, err)
	}
}

func TestDeletedModelLeavesOtherLanesAndCalibrationHighWaterIntact(t *testing.T) {
	pg := Postgres{DB: operatorDB(t)}
	ctx := t.Context()
	id, other := newOperatorNode(t, pg), newOperatorNode(t, pg)
	model := "demo/" + randomID()
	saveConfig(t, pg, id, modelArgs(model))
	run := func(query string, args ...any) {
		t.Helper()
		if _, err := pg.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	run(`INSERT INTO remote_code_rejection(model_name,commit_hash) VALUES($1,$2)`, model, reviewedCommit)
	t.Cleanup(func() { pg.DB.Exec("DELETE FROM remote_code_rejection WHERE model_name=$1", model) })
	run(`INSERT INTO model_profiles(provider_id,model_name,profile,sync_revision,base_residency_mb,max_reported_context_length)
      VALUES($1,$2,'{"calibration_unsupported":true}',1,100,8192)`, other, model)
	run(`INSERT INTO lane_displacements(provider_id,lane_id,model_name,lane_config,reason) VALUES
        ($1,'m',$2,'{}','probe'),($1,'alias','stale',jsonb_build_object('model',$2::text),'probe'),($1,'other','other','{}','probe')`, other, model)
	run(`INSERT INTO lane_locks(provider_id,lane_id,restore_lanes) VALUES($1,'*',jsonb_build_object(
        'first',jsonb_build_object('lane_config',jsonb_build_object('model',$2::text)),
        'second','{"lane_config":{"model":"other"},"sleeping":true}'::jsonb))`, other, model)
	if declines, err := pg.RemoteCodeRejections(ctx, []string{model}); err != nil || declines[model] != reviewedCommit {
		t.Fatal(declines, err)
	}
	configured, reset, err := pg.ForgetDeletedModel(ctx, model)
	if err != nil || !slices.Equal(configured, []int64{id}) || !slices.Equal(reset, []int64{other}) {
		t.Fatal(configured, reset, err)
	}
	if cfg, err := pg.Config(ctx, id); err != nil || cfg.Revision != 2 || string(cfg.Entries) != "[]" {
		t.Fatal(cfg, err)
	}
	var ok bool
	err = pg.DB.QueryRowContext(ctx, `SELECT
        (SELECT restore_lanes='{"second":{"lane_config":{"model":"other"},"sleeping":true}}'::jsonb FROM lane_locks WHERE provider_id=$1)
        AND (SELECT count(*)=1 AND bool_and(model_name='other') FROM lane_displacements WHERE provider_id=$1)
        AND (SELECT profile='{}' AND base_residency_mb IS NULL AND max_reported_context_length=8192 AND sync_revision=2 FROM model_profiles WHERE provider_id=$1 AND model_name=$2)
        AND NOT EXISTS(SELECT FROM remote_code_rejection WHERE model_name=$2)`, other, model).Scan(&ok)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
}

type deletionFixture struct{ laneOpsFixture }

func (deletionFixture) ForgetDeletedModel(context.Context, string) ([]int64, []int64, error) {
	return []int64{7}, nil, nil
}

func TestDeletionStopsOnlyMatchingLanesAndFencesStaleReports(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	store := &deletionFixture{laneOpsFixture{events: make(chan unloadEvent, 4)}}
	o := Operations{Registry: r, Store: store}
	for {
		snapshot, err := r.Snapshot(7)
		if err == nil && snapshot.HasStatus {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	r.mu.Lock()
	s := r.sessions[7]
	s.Runtime["lanes"] = json.RawMessage(`[{"lane_id":"main","model":"org/model","lane_config":{"model":"org/model"}},{"lane_id":"sibling","model":"other","lane_config":{"model":"other"}}]`)
	r.mu.Unlock()
	done := make(chan error, 1)
	go func() { _, _, err := o.deleteModel(ctx, "org/model"); done <- err }()
	var cmd struct {
		ID     string `json:"cmd_id"`
		Action string
		Params map[string]any
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "delete_lane" || cmd.Params["expected_model"] != "org/model" || cmd.Params["lane_id"] != "main" {
		t.Fatal(cmd, err)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"cmd_id": cmd.ID, "type": "command_result", "success": true}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := r.receive(s, Frame{Type: "hello", Capabilities: []string{"org/model", "other"}, Configured: []string{"org/model", "other"}}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rows, ok := s.desiredLaneSet("", nil)
	if !ok || len(rows) != 1 || rows[0].(map[string]any)["model"] != "other" || !slices.Equal(s.Capabilities, []string{"other"}) || !slices.Equal(s.Configured, s.Capabilities) {
		t.Fatal(rows, s.Capabilities, s.Configured)
	}
	if r.manualRejection(s, "org/model") == "" || r.canRestore(s, &restoreWork{model: "org/model", command: "add_lane"}, &residencyAction{}) {
		t.Fatal("deleted model can be reloaded")
	}
}

func TestDeletedModelCannotReturnThroughArchivedBenchmarkCommands(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 7, Heartbeat: time.Now(), HasStatus: true}}
	r.sessions[7] = s
	r.SetBenchmarkJournal(1, JournalHold{Provider: 7, Model: "gone", Lane: "old"})
	r.SetBenchmarkJournal(2, JournalHold{Provider: 7, Model: "other", Lane: "keep"})
	r.forgetLiveModel("gone")
	if r.benchmarkAllows(s, "gone", "", nil) || r.journalHolds[1].Provider != 0 || r.journalHolds[2].Provider != 7 {
		t.Fatal(r.journalHolds)
	}
	config := map[string]any{"model": "gone"}
	for _, c := range []struct {
		action string
		params map[string]any
	}{
		{"add_lane", config},
		{"reconfigure_lane", map[string]any{"updates": config}},
		{"apply_lanes", map[string]any{"lanes": []map[string]any{config}}},
		{"apply_lanes", map[string]any{"lanes": []any{config}}},
	} {
		if _, err := r.Command(t.Context(), 7, c.action, c.params); err != errColdSuperseded {
			t.Fatal(c, err)
		}
	}
	if s.wouldLoadDeletedModel("add_lane", map[string]any{"model": "other"}) {
		t.Fatal("blocked unrelated model")
	}
}

func TestDeletedModelCannotBeReplayedFromLegacyNightlyJournal(t *testing.T) {
	pg := Postgres{DB: operatorDB(t)}
	ctx := t.Context()
	id := newOperatorNode(t, pg)
	model := "demo/" + randomID()
	_, err := pg.DB.ExecContext(ctx, `INSERT INTO nightly_benchmarks(model_provider_id,recovery)
        VALUES($1,jsonb_build_object('provider_id',$2::int,'model','other','lane_id','primary',
           'removed_lanes',jsonb_build_array(jsonb_build_object('model',$3::text,'lane_id','gone'),jsonb_build_object('model','keep','lane_id','keep')),
           'slept_lanes',jsonb_build_array(jsonb_build_object('model',$3::text,'lane_id','gone2'))))`, -id, id, model)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.DB.Exec("DELETE FROM nightly_benchmarks WHERE model_provider_id=$1", -id) })
	if _, _, err := pg.ForgetDeletedModel(ctx, model); err != nil {
		t.Fatal(err)
	}
	// Recovery replays every entry in these arrays as add_lane or wake_lane.
	var replay struct {
		Removed []laneTelemetry `json:"removed_lanes"`
		Slept   []laneTelemetry `json:"slept_lanes"`
		Model   string
	}
	var raw []byte
	if err := pg.DB.QueryRowContext(ctx, `SELECT recovery FROM nightly_benchmarks WHERE model_provider_id=$1`, -id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &replay); err != nil || replay.Model != "other" || len(replay.Removed) != 1 || replay.Removed[0].ID != "keep" || len(replay.Slept) != 0 {
		t.Fatal(string(raw), err)
	}
}
