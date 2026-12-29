package worker

import (
	"context"
	"encoding/json"
	"logos.local/orchestrator/profiles"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func TestAutoShareTakesOnlyTheNodesThatFit(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}},{"memory_total_mb":24000,"extra":{"index":1}}]}`)
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{
			{ID: 7, Name: "online", Platform: "cuda"},
			{ID: 8, Name: "offline", Platform: "cuda"},
			{ID: 9, Name: "mac", Platform: "metal"},
			{ID: 11, Name: "reserved", Platform: "cuda", Reserved: true},
			{ID: 12, Name: "own", Platform: "cuda", HasConfig: true},
			{ID: 14, Name: "removed", Platform: "cuda"},
		},
		states:    map[int64]string{14: "excluded"},
		targetCfg: `[]`}
	o := Operations{Registry: r, Store: f, Secret: "ops"}
	done := make(chan struct{})
	go func() { o.AutoShare(ctx, shareScope{All: true}); close(done) }()
	for _, action := range []string{"validate_node_config", "sync_node_config"} {
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
			t.Fatal(cmd, err)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"applied": true}}); err != nil {
			t.Fatal(err)
		}
	}
	<-done
	if len(f.set) != 1 || f.set[7] != "shared" {
		t.Fatal("only the connected node that fits takes the configuration", f.set)
	}
	if len(f.audits) != 1 || !strings.HasPrefix(f.audits[0], "provider.config_shared/") {
		t.Fatal("an automatic share is written to the audit log", f.audits)
	}
}

func TestAutoShareSkipsAModelWithoutAProvenCalibrationAndANodeWithTooFewGPUs(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}}]}`)
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "small", Platform: "cuda"}}, targetCfg: `[]`}
	o := Operations{Registry: r, Store: f, Secret: "ops"}

	o.AutoShare(ctx, shareScope{All: true})
	f.source.Profile = shareProfile(t, `{"tensor_parallel_size":1}`)
	o.AutoShare(ctx, shareScope{All: true})

	if len(f.set) != 0 {
		t.Fatal(f.set)
	}
}

func TestAutoShareRunsOnceForTriggersThatComeCloseTogether(t *testing.T) {
	old := shareSettle
	shareSettle = 20 * time.Millisecond
	t.Cleanup(func() { shareSettle = old })
	r := NewRegistry(time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runs := make(chan struct{}, 8)
	go r.RunAutoShare(ctx, func(context.Context, shareScope) { runs <- struct{}{} })

	for i := 0; i < 5; i++ {
		r.requestAutoShare()
	}
	select {
	case <-runs:
	case <-time.After(2 * time.Second):
		t.Fatal("the pass did not run")
	}
	select {
	case <-runs:
		t.Fatal("the triggers made more than one pass")
	case <-time.After(150 * time.Millisecond):
	}

	r.requestAutoShare()
	select {
	case <-runs:
	case <-time.After(2 * time.Second):
		t.Fatal("a later trigger makes another pass")
	}
	(&Registry{}).requestAutoShare() // a registry that nobody set up ignores the trigger
}

func TestAutoShareRemovesANodeThatRefusesTheSettingsAndKeepsWhy(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}},{"memory_total_mb":24000,"extra":{"index":1}}]}`)
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "online", Platform: "cuda"}}, targetCfg: `[]`}
	o := Operations{Registry: r, Store: f, Secret: "ops"}
	key := shareKey{3, "m", 7}

	answer := func(actions []string, success bool, reason string) {
		for _, action := range actions {
			var cmd operatorCommand
			if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
				t.Fatal(cmd, err)
			}
			reply := map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": success}
			if !success {
				reply["errors"] = []string{reason}
			}
			if err := wsjson.Write(ctx, peer, reply); err != nil {
				t.Fatal(err)
			}
		}
	}

	done := make(chan struct{})
	go func() { o.AutoShare(ctx, shareScope{All: true}); close(done) }()
	answer([]string{"validate_node_config"}, false, "the worker refused the settings")
	<-done
	if f.set[7] != "excluded" || r.shareFailure(key) != "the worker refused the settings" {
		t.Fatal("a node that refuses the settings is removed and keeps the reason", f.set, r.shareFailure(key))
	}

	// An admin adds the node later: the same call as the automatic one, and it clears the reason when it succeeds.
	errc := make(chan error, 1)
	go func() { errc <- o.applyShare(ctx, 3, "m", 7, nil, true) }()
	answer([]string{"validate_node_config", "sync_node_config"}, true, "")
	if err := <-errc; err != nil || f.set[7] != "shared" || r.shareFailure(key) != "" {
		t.Fatal("adding the node later takes the settings and clears the reason", err, f.set, r.shareFailure(key))
	}

	if !(&shareFailures{}).note(key, "a") || (func() bool { var s shareFailures; s.note(key, "a"); return s.note(key, "a") })() {
		t.Fatal("a reason counts as new only when its text changes")
	}
}

func TestTriggersForNodesMakeOnePassWithTheScopeOfAll(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.requestAutoShare(7)
	r.requestAutoShare(8)
	if got := r.shareQueue.take(); got.All || !got.Nodes[7] || !got.Nodes[8] || got.Nodes[9] {
		t.Fatal("triggers for nodes add up", got)
	}
	r.requestAutoShare(7)
	r.requestAutoShare()
	if got := r.shareQueue.take(); !got.All || !got.covers(42) {
		t.Fatal("a trigger without a node covers every node", got)
	}
	if got := r.shareQueue.take(); got.All || len(got.Nodes) != 0 {
		t.Fatal("a pass starts with an empty scope", got)
	}
}

func TestAutoShareLeavesAModelAloneWhenNoNodeOfTheScopeIsInvolved(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx := t.Context()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "a", Platform: "cuda"}, {ID: 8, Name: "b", Platform: "cuda", Reserved: true}}}
	o := Operations{Registry: r, Store: f, Secret: "ops"}

	o.AutoShare(ctx, shareScope{Nodes: map[int64]bool{99: true}})
	if f.sourceReads != 0 {
		t.Fatal("no node of the scope gives or takes: the calibration is not read", f.sourceReads)
	}
	o.AutoShare(ctx, shareScope{Nodes: map[int64]bool{8: true}})
	if f.sourceReads != 0 {
		t.Fatal("the only node of the scope is reserved: nothing to give", f.sourceReads)
	}
	o.AutoShare(ctx, shareScope{Nodes: map[int64]bool{7: true}})
	if f.sourceReads != 1 {
		t.Fatal("a node of the scope could take the model", f.sourceReads)
	}
	o.AutoShare(ctx, shareScope{Nodes: map[int64]bool{3: true}})
	if f.sourceReads != 2 {
		t.Fatal("the node that gives is in the scope", f.sourceReads)
	}
}

type changedProfiles struct{ retryProfiles }

func (changedProfiles) Echo(context.Context, int64, map[string]profiles.Profile) (profiles.EchoResult, error) {
	return profiles.EchoResult{Changed: []string{"m"}}, nil
}

func TestAStoredCalibrationRequestsTheAutomaticSharingOfItsNode(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.Profiles = changedProfiles{}
	s := &session{Snapshot: Snapshot{Provider: 7}, life: t.Context()}
	r.sessions[7] = s
	f := Frame{Type: "status", Runtime: map[string]json.RawMessage{"model_profiles": json.RawMessage(`{"m":{"sync_revision":3}}`)}}

	if err := r.syncReported(s, f); err != nil {
		t.Fatal(err)
	}
	if got := r.shareQueue.take(); got.All || !got.Nodes[7] {
		t.Fatal("a stored calibration without a new key report asks for a pass for its node", got)
	}
}

func TestAutoShareDoesNotGiveTheConfigurationToANodeThatAnAdminRemovedMeanwhile(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}},{"memory_total_mb":24000,"extra":{"index":1}}]}`)
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers:   []shareProvider{{ID: 7, Name: "online", Platform: "cuda"}},
		laterStates: map[int64]string{7: "excluded"}, targetCfg: `[]`}
	o := Operations{Registry: r, Store: f, Secret: "ops"}
	done := make(chan struct{})
	go func() { o.AutoShare(ctx, shareScope{All: true}); close(done) }()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the pass waited for a worker: it tried to give the configuration to a node that was removed")
	}
	if len(f.set) != 0 || len(f.audits) != 0 {
		t.Fatal("a removal that came meanwhile stays", f.set, f.audits)
	}
}

func TestAutoShareLeavesSettingsThatAnAdminSavedMeanwhileAlone(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}},{"memory_total_mb":24000,"extra":{"index":1}}]}`)
	r.mu.Unlock()
	// The list says that node 7 has no settings, but its stored configuration has some by the time the save reads it.
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "online", Platform: "cuda"}},
		targetCfg: `[{"model_name":"m","capability":{"max_num_seqs":4},"overrides":{}}]`}
	o := Operations{Registry: r, Store: f, Secret: "ops"}
	done := make(chan struct{})
	go func() { o.AutoShare(ctx, shareScope{All: true}); close(done) }()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the pass sent the settings to a worker that the node would have replaced")
	}
	if len(f.set) != 0 || len(f.audits) != 0 {
		t.Fatal("the settings of the admin stay", f.set, f.audits)
	}
}
