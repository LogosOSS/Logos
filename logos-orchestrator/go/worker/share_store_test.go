package worker

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
)

// shareStoreFixture creates three worker nodes and removes them, and what refers to them, at the end of the test.
func shareStoreFixture(t *testing.T) (Postgres, context.Context, [3]int64) {
	t.Helper()
	db := operatorDB(t)
	ctx := t.Context()
	var ids [3]int64
	for i := range ids {
		if err := db.QueryRowContext(ctx, `INSERT INTO providers(name,auth_name,auth_format,provider_type) VALUES($1,'','{}','logosnode') RETURNING id`,
			"share-store-"+randomID()).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, id := range ids {
			if _, err := db.Exec(`DELETE FROM audit_log WHERE target_type='provider' AND target_id=$1::text AND action LIKE 'test.%'`, id); err != nil {
				t.Error(err)
			}
			if _, err := db.Exec(`DELETE FROM providers WHERE id=$1`, id); err != nil {
				t.Error(err)
			}
		}
	})
	return Postgres{DB: db}, ctx, ids
}

func TestShareDecisionsAreStoredAndAnExcludedNodeStaysOutForEverySource(t *testing.T) {
	p, ctx, ids := shareStoreFixture(t)
	source, other, target := ids[0], ids[1], ids[2]
	model := "org/" + randomID()

	if err := p.setShare(ctx, source, model, target, "shared", nil); err != nil {
		t.Fatal(err)
	}
	states, err := p.shareStates(ctx, source, model)
	if err != nil || states[target] != "shared" {
		t.Fatal(states, err)
	}
	if states, err = p.shareStates(ctx, other, model); err != nil || len(states) != 0 {
		t.Fatal("another source does not see what the first source shares", states, err)
	}

	// A model that an admin deletes from a node leaves the sharing of every source for that node.
	fresh, err := p.excludeModel(ctx, target, model, nil)
	if err != nil || !fresh {
		t.Fatal("the first deletion is new", fresh, err)
	}
	if states, _ = p.shareStates(ctx, source, model); states[target] != "excluded" {
		t.Fatal("the node that took the configuration is out of the sharing now", states)
	}
	if states, _ = p.shareStates(ctx, other, model); states[target] != "excluded" {
		t.Fatal("the node is out for every source", states)
	}
	if fresh, err = p.excludeModel(ctx, target, model, nil); err != nil || fresh {
		t.Fatal("a second deletion of the same model is not new", fresh, err)
	}

	// Taking the configuration again, or connecting the model again, lifts the exclusion.
	if err = p.setShare(ctx, source, model, target, "shared", nil); err != nil {
		t.Fatal(err)
	}
	if states, _ = p.shareStates(ctx, other, model); len(states) != 0 {
		t.Fatal("a node that took the configuration is no longer excluded", states)
	}
	if _, err = p.excludeModel(ctx, target, model, nil); err != nil {
		t.Fatal(err)
	}
	if err = p.liftExclusion(ctx, target, model); err != nil {
		t.Fatal(err)
	}
	var own int
	if err = p.DB.QueryRowContext(ctx, `SELECT count(*) FROM node_model_shares WHERE source_provider_id=$1 AND target_provider_id=$1 AND model_name=$2`, target, model).Scan(&own); err != nil || own != 0 {
		t.Fatal("connecting the model again forgets the deletion of the node", own, err)
	}
	if states, _ = p.shareStates(ctx, source, model); states[target] != "excluded" {
		t.Fatal("the node stays out of the sharing it was removed from until an admin adds it again", states)
	}
}

func TestPruneSharesDropsTheDecisionsOfAModelThatItsSourceNoLongerHas(t *testing.T) {
	p, ctx, ids := shareStoreFixture(t)
	source, target := ids[0], ids[2]
	kept, gone := "org/kept-"+randomID(), "org/gone-"+randomID()
	for _, model := range []string{kept, gone} {
		if err := p.setShare(ctx, source, model, target, "shared", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.DB.ExecContext(ctx, `INSERT INTO node_model_config(provider_id,model_name,capability,overrides) VALUES($1,$2,'{"max_num_seqs":4}','{}')`, source, kept); err != nil {
		t.Fatal(err)
	}
	if _, err := p.excludeModel(ctx, ids[1], gone, nil); err != nil {
		t.Fatal(err)
	}

	if err := p.pruneShares(ctx); err != nil {
		t.Fatal(err)
	}
	if states, _ := p.shareStates(ctx, source, kept); states[target] != "shared" {
		t.Fatal("the model that the source still has keeps its decisions", states)
	}
	if states, _ := p.shareStates(ctx, source, gone); states[target] != "" {
		t.Fatal("the decisions of a model that the source lost are dropped", states)
	}
	if states, _ := p.shareStates(ctx, source, gone); states[ids[1]] != "excluded" {
		t.Fatal("the deletion of a model from a node stays", states)
	}
}

func TestSharesListTheOtherNodesWithPlatformReservationAndSettings(t *testing.T) {
	p, ctx, ids := shareStoreFixture(t)
	model := "org/" + randomID()
	if err := p.SetPlatform(ctx, ids[0], "cuda"); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPlatform(ctx, ids[1], "metal"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DB.ExecContext(ctx, `UPDATE providers SET reserved=true WHERE id=$1`, ids[2]); err != nil {
		t.Fatal(err)
	}
	// An entry without settings, as "Connect model" makes it, is no configuration. One with settings is.
	if _, err := p.DB.ExecContext(ctx, `INSERT INTO node_model_config(provider_id,model_name,capability,overrides) VALUES($1,$3,'{}','{}'),($2,$3,'{"max_num_seqs":4}','{}')`, ids[1], ids[2], model); err != nil {
		t.Fatal(err)
	}

	got, err := p.shareProviders(ctx, ids[0], model)
	if err != nil {
		t.Fatal(err)
	}
	var mine []shareProvider
	for _, v := range got {
		if slices.Contains(ids[:], v.ID) {
			mine = append(mine, v)
		}
	}
	if len(mine) != 2 || mine[0].ID != ids[1] || mine[1].ID != ids[2] {
		t.Fatal("the source is not in its own list", mine)
	}
	if mine[0].Platform != "metal" || mine[0].Reserved || mine[0].HasConfig || mine[0].Calibration != "" {
		t.Fatal(mine[0])
	}
	if !mine[1].Reserved || !mine[1].HasConfig || mine[1].Platform != "" {
		t.Fatal(mine[1])
	}

	calibrations, err := p.shareCalibrations(ctx, model, []int64{ids[1], ids[2]})
	if err != nil || calibrations[ids[1]] != calibrationNone || calibrations[ids[2]] != calibrationNone {
		t.Fatal(calibrations, err)
	}
	if platform, err := p.Platform(ctx, ids[0]); err != nil || platform != "cuda" {
		t.Fatal(platform, err)
	}
	if platform, err := p.Platform(ctx, -1); err != nil || platform != "" {
		t.Fatal("a node that does not exist has no platform", platform, err)
	}
}

func TestShareSourceReadsThePlatformAndOnlyModelsWithACalibrationAreSources(t *testing.T) {
	p, ctx, ids := shareStoreFixture(t)
	model := "org/" + randomID()
	if err := p.SetPlatform(ctx, ids[0], "cuda"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DB.ExecContext(ctx, `INSERT INTO node_model_config(provider_id,model_name,capability,overrides) VALUES($1,$2,'{"max_num_seqs":4}','{}')`, ids[0], model); err != nil {
		t.Fatal(err)
	}

	src, err := p.shareSource(ctx, ids[0], model)
	if err != nil || src.Platform != "cuda" {
		t.Fatal(src, err)
	}
	if _, reason := shareProofFor(model, src.Platform, src.Profile); reason == "" {
		t.Fatal("a model without a calibration proves nothing")
	}
	if _, err = p.shareSource(ctx, -1, model); err != sql.ErrNoRows {
		t.Fatal("a node that does not exist has no source", err)
	}
	refs, err := p.shareSources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(refs, func(r shareSourceRef) bool { return r.Provider == ids[0] && r.Model == model }) {
		t.Fatal("a model without a calibration is no source", refs)
	}
}

func TestAnAuditEntryNamesTheActionTheNodeAndTheUserIfThereIsOne(t *testing.T) {
	p, ctx, ids := shareStoreFixture(t)
	if err := p.audit(ctx, "test.share", ids[0], nil, map[string]any{"model": "m", "automatic": true}); err != nil {
		t.Fatal(err)
	}
	var user sql.NullString
	var model string
	if err := p.DB.QueryRowContext(ctx, `SELECT actor_username, after_state->>'model' FROM audit_log WHERE action='test.share' AND target_id=$1::text`, ids[0]).Scan(&user, &model); err != nil {
		t.Fatal(err)
	}
	if user.Valid || model != "m" {
		t.Fatal("an action of Logos itself has no user", user, model)
	}
	var count int
	if err := p.DB.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE action='test.share'`).Scan(&count); err != nil || count < 1 {
		t.Fatal(fmt.Sprint(count), err)
	}
}
