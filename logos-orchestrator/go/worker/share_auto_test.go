package worker

import (
	"context"
	"encoding/json"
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
	go func() { o.AutoShare(ctx); close(done) }()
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

	o.AutoShare(ctx)
	f.source.Profile = shareProfile(t, `{"tensor_parallel_size":1}`)
	o.AutoShare(ctx)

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
	go r.RunAutoShare(ctx, func(context.Context) { runs <- struct{}{} })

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
