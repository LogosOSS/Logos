package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestSharedEntryTakesSettingsButKeepsTheOwnPlacement(t *testing.T) {
	source := ConfigEntry{Model: "m",
		Capability: map[string]any{"tensor_parallel_size": 2.0, "kv_cache_memory_bytes": "4G", "gpu_devices": "0,1", "max_num_seqs": 32.0},
		Overrides: map[string]any{"max_model_len": 8192.0, "pipeline_parallel_size": 1.0, "quantization": "fp8",
			"extra_args": []any{"--trust-remote-code", "--code_revision", "abc", "--revision=abc", "--code-revision=def", "--keep"}}}
	own := &ConfigEntry{Model: "m", Capability: map[string]any{"tensor_parallel_size": 1.0, "kv_cache_memory_bytes": "2G", "dtype": "auto"}, Overrides: map[string]any{"max_model_len": 4096.0, "enforce_eager": true}}

	got := sharedEntry("m", source, own)
	want := ConfigEntry{Model: "m",
		Capability: map[string]any{"max_num_seqs": 32.0, "tensor_parallel_size": 1.0, "kv_cache_memory_bytes": "2G"},
		Overrides:  map[string]any{"quantization": "fp8", "max_model_len": 4096.0, "extra_args": []any{"--revision=abc", "--keep"}}}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Fatal(string(a), string(b))
	}

	fresh := sharedEntry("m", source, nil)
	for _, key := range notSharedKeys {
		if _, ok := fresh.Capability[key]; ok {
			t.Fatal("a node without an entry takes no placement", key)
		}
		if _, ok := fresh.Overrides[key]; ok {
			t.Fatal("a node without an entry takes no placement", key)
		}
	}
	if len(source.Capability) != 4 || len(source.Overrides) != 4 {
		t.Fatal("the source entry stays as it is")
	}
}

type shareFixture struct {
	*laneOpsFixture
	mu        sync.Mutex
	source    shareSource
	providers []shareProvider
	states    map[int64]string
	set       map[int64]string
	excluded  []string
	lifted    []string
	audits    []string
	targetCfg string
	// sourceReads counts the reads of a calibration of a source node.
	sourceReads int
	// laterStates, if set, is what every read of the states after the first one answers: an admin decided meanwhile.
	laterStates map[int64]string
	stateReads  int
}

func (f *shareFixture) shareSource(_ context.Context, id int64, _ string) (shareSource, error) {
	f.mu.Lock()
	f.sourceReads++
	f.mu.Unlock()
	if id != 3 {
		return shareSource{}, sql.ErrNoRows
	}
	return f.source, nil
}
func (f *shareFixture) shareProviders(context.Context, int64, string) ([]shareProvider, error) {
	return f.providers, nil
}
func (f *shareFixture) shareCalibrations(_ context.Context, _ string, ids []int64) (map[int64]string, error) {
	out := map[int64]string{}
	for _, p := range f.providers {
		if slices.Contains(ids, p.ID) {
			out[p.ID] = p.Calibration
		}
	}
	return out, nil
}
func (f *shareFixture) shareSources(context.Context) ([]shareSourceRef, error) {
	return []shareSourceRef{{Provider: 3, Model: "m"}}, nil
}
func (f *shareFixture) pruneShares(context.Context) error { return nil }
func (f *shareFixture) audit(_ context.Context, action string, node int64, _ *int64, after map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, fmt.Sprintf("%s/%d/%v", action, node, after["model"]))
	return nil
}
func (f *shareFixture) liftExclusion(_ context.Context, node int64, model string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lifted = append(f.lifted, fmt.Sprintf("%d/%s", node, model))
	return nil
}
func (f *shareFixture) excludeModel(_ context.Context, node int64, model string, _ *int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.excluded = append(f.excluded, fmt.Sprintf("%d/%s", node, model))
	if f.states == nil {
		f.states = map[int64]string{}
	}
	f.states[node] = "excluded"
	return true, nil
}
func (f *shareFixture) shareStates(context.Context, int64, string) (map[int64]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stateReads++
	if f.laterStates != nil && f.stateReads > 1 {
		return maps.Clone(f.laterStates), nil
	}
	return maps.Clone(f.states), nil
}
func (f *shareFixture) setShare(_ context.Context, source int64, model string, target int64, state string, _ *int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.set == nil {
		f.set = map[int64]string{}
	}
	f.set[target] = state
	return nil
}
func (f *shareFixture) Config(_ context.Context, id int64) (NodeConfig, error) {
	switch id {
	case 3:
		return NodeConfig{Revision: 5, Entries: json.RawMessage(`[{"model_name":"m","capability":{"tensor_parallel_size":2,"kv_cache_memory_bytes":"4G"},"overrides":{"quantization":"fp8","max_model_len":8192}}]`)}, nil
	case 7:
		return NodeConfig{Revision: 2, Entries: json.RawMessage(f.targetCfg)}, nil
	}
	return NodeConfig{}, sql.ErrNoRows
}

func shareNodeStates(t *testing.T, body []byte) map[int64]string {
	t.Helper()
	var got struct {
		Proven bool
		Nodes  []struct {
			ID    int64 `json:"provider_id"`
			State string
		}
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err, string(body))
	}
	out := map[int64]string{}
	for _, n := range got.Nodes {
		out[n.ID] = n.State
	}
	return out
}

func TestSharesListNodesOfTheSamePlatformWithTheirState(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}},{"memory_total_mb":24000,"extra":{"index":1}}]}`)
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{
			{ID: 7, Name: "online", Platform: "cuda"},
			{ID: 8, Name: "offline", Platform: "cuda"},
			{ID: 9, Name: "mac", Platform: "metal"},
			{ID: 10, Name: "silent"},
			{ID: 11, Name: "reserved", Platform: "cuda", Reserved: true},
			{ID: 12, Name: "own", Platform: "cuda", HasConfig: true},
			{ID: 13, Name: "taken", Platform: "cuda", Calibration: calibrationOutdated},
			{ID: 14, Name: "removed", Platform: "cuda"},
		},
		states: map[int64]string{13: "shared", 14: "excluded"}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})

	w := call("node_config/shares", `{"provider_id":3,"model":"m"}`)

	got := shareNodeStates(t, w.Body.Bytes())
	want := map[int64]string{7: shareStatePending, 8: shareStatePending, 11: shareStateAvailable, 12: shareStateAvailable, 13: shareStateShared, 14: shareStateExcluded}
	if w.Code != 200 || len(got) != len(want) {
		t.Fatal(w.Code, got, w.Body)
	}
	for id, state := range want {
		if got[id] != state {
			t.Fatal(id, got[id], state, got)
		}
	}
	if !strings.Contains(w.Body.String(), `"calibration":"outdated"`) {
		t.Fatal("the list carries the calibration state of each node", w.Body)
	}
	if _, listed := got[9]; listed {
		t.Fatal("a node of another platform is not listed")
	}
	if _, listed := got[10]; listed {
		t.Fatal("a node without a known platform is not listed")
	}

	f.source.Profile = shareProfile(t, `{"tensor_parallel_size":2}`)
	call = operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})
	var answer struct {
		Proven bool
		Reason string
		Nodes  []struct {
			ID    int64 `json:"provider_id"`
			State string
		}
	}
	if err := json.Unmarshal(call("node_config/shares", `{"provider_id":3,"model":"m"}`).Body.Bytes(), &answer); err != nil || answer.Proven || !strings.Contains(answer.Reason, "no successful calibration") {
		t.Fatal("a model without a calibration cannot be shared", answer)
	}
	if len(answer.Nodes) != 1 || answer.Nodes[0].State != "shared" {
		t.Fatal("only the nodes that already took the configuration stay in the list, so that they can be updated or removed", answer)
	}
	if w = call("node_config/shares", `{"provider_id":4,"model":"m"}`); w.Code != 404 {
		t.Fatal(w.Code, w.Body)
	}
	if w = call("node_config/shares", `{"provider_id":3}`); w.Code != 422 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestSharesMarkANodeWithTooFewGPUsAsAvailable(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}}]}`)
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "small", Platform: "cuda"}}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})

	body := call("node_config/shares", `{"provider_id":3,"model":"m"}`).Body.Bytes()

	if got := shareNodeStates(t, body); got[7] != shareStateAvailable || !strings.Contains(string(body), shareTooFewGPUs) {
		t.Fatal(got, string(body))
	}
}

func TestShareAddValidatesOnTheTargetWorkerAndKeepsItsPlacement(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "online", Platform: "cuda", HasConfig: true}, {ID: 8, Name: "offline", Platform: "cuda"}, {ID: 9, Name: "mac", Platform: "metal"}},
		targetCfg: `[{"model_name":"m","capability":{"tensor_parallel_size":1,"kv_cache_memory_bytes":"2G"},"overrides":{"max_model_len":4096,"dtype":"auto"}}]`}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})
	done := make(chan []byte, 1)
	go func() {
		done <- call("node_config/share_add", `{"provider_id":3,"model":"m","targets":[7,8,9,99],"user_id":1}`).Body.Bytes()
	}()
	command := func(action string) operatorCommand {
		t.Helper()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
			t.Fatal(cmd, err)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"applied": true}}); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	validate := command("validate_node_config")
	entry := validate.Params["entries"].([]any)[0].(map[string]any)
	capability, overrides := entry["capability"].(map[string]any), entry["overrides"].(map[string]any)
	if capability["tensor_parallel_size"] != 1.0 || capability["kv_cache_memory_bytes"] != "2G" || overrides["max_model_len"] != 4096.0 || overrides["quantization"] != "fp8" {
		t.Fatal("the node keeps its own placement and takes the other settings", entry)
	}
	if _, kept := overrides["dtype"]; kept {
		t.Fatal("the settings of the source replace the others", entry)
	}
	command("sync_node_config")

	var answer struct {
		Results []struct {
			ID    int64 `json:"provider_id"`
			OK    bool
			Error string
		}
	}
	if err := json.Unmarshal(<-done, &answer); err != nil || len(answer.Results) != 4 {
		t.Fatal(err, answer)
	}
	for i, wantOK := range []bool{true, false, false, false} {
		if answer.Results[i].OK != wantOK || (!wantOK && answer.Results[i].Error == "") {
			t.Fatal(i, answer.Results[i])
		}
	}
	if !strings.Contains(answer.Results[1].Error, "not connected") || !strings.Contains(answer.Results[2].Error, "another platform") {
		t.Fatal(answer.Results)
	}
	if len(f.set) != 1 || f.set[7] != "shared" {
		t.Fatal("only the node that took the configuration is recorded", f.set)
	}
}

func TestShareAddRefusesAModelWithoutAProvenCalibration(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, `{"tensor_parallel_size":2}`)},
		providers: []shareProvider{{ID: 7, Name: "online", Platform: "cuda"}}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})

	w := call("node_config/share_add", `{"provider_id":3,"model":"m","targets":[7]}`)

	if w.Code != 409 || len(f.set) != 0 {
		t.Fatal(w.Code, w.Body, f.set)
	}
}

func TestShareRemoveExcludesTheNodeAndKeepsItsConfiguration(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, _ := coldPeer(t, r)
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, providers: []shareProvider{{ID: 7, Name: "n", Platform: "cuda"}}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})

	if w := call("node_config/share_remove", `{"provider_id":3,"model":"m","target":7}`); w.Code != 200 || f.set[7] != "excluded" {
		t.Fatal(w.Code, w.Body, f.set)
	}
	if w := call("node_config/share_remove", `{"provider_id":3,"model":"m","target":99}`); w.Code != 404 || f.set[99] != "" {
		t.Fatal("a target that is no worker node is refused", w.Code, w.Body, f.set)
	}
	if w := call("node_config/share_remove", `{"provider_id":3,"model":"m"}`); w.Code != 422 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestShareRemoveWithDisconnectNeedsTheWorkerAndChangesNothingWithout(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, _ := coldPeer(t, r)
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, states: map[int64]string{7: "shared"}, providers: []shareProvider{{ID: 7, Name: "n", Platform: "cuda"}}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})

	w := call("node_config/share_remove", `{"provider_id":3,"model":"m","target":7,"disconnect":true}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "must be online") {
		t.Fatal(w.Code, w.Body)
	}
	if len(f.set) != 0 {
		t.Fatal("the node stays in the sharing when the model cannot be disconnected", f.set)
	}
}

func TestShareRemoveWithDisconnectDeletesTheConfigurationOfTheModel(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, states: map[int64]string{7: "shared"}, providers: []shareProvider{{ID: 7, Name: "n", Platform: "cuda"}},
		targetCfg: `[{"model_name":"m","capability":{"tensor_parallel_size":1},"overrides":{}}]`}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})
	done := make(chan string, 1)
	go func() {
		w := call("node_config/share_remove", `{"provider_id":3,"model":"m","target":7,"disconnect":true,"user_id":1}`)
		done <- fmt.Sprint(w.Code, " ", w.Body.String())
	}()
	for _, action := range []string{"validate_node_config", "sync_node_config"} {
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
			t.Fatal(cmd, err)
		}
		if action == "validate_node_config" && len(cmd.Params["entries"].([]any)) != 0 {
			t.Fatal("the worker validates the list without the model", cmd.Params)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"applied": true}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := <-done; !strings.HasPrefix(got, "200 ") || !strings.Contains(got, `"disconnected":true`) {
		t.Fatal(got)
	}
	if f.set[7] != "excluded" {
		t.Fatal("the node leaves the sharing", f.set)
	}
}

func TestShareApplyUpdatesOnlyTheNodesThatTookTheConfiguration(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true}
	r.mu.Unlock()
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, targetCfg: `[]`, states: map[int64]string{7: "shared", 8: "shared", 9: "excluded"}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})
	done := make(chan []byte, 1)
	go func() { done <- call("node_config/share_apply", `{"provider_id":3,"model":"m"}`).Body.Bytes() }()
	for _, action := range []string{"validate_node_config", "sync_node_config"} {
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
			t.Fatal(cmd, err)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"applied": true}}); err != nil {
			t.Fatal(err)
		}
	}
	var answer struct {
		Results []struct {
			ID    int64 `json:"provider_id"`
			OK    bool
			Error string
		}
	}
	if err := json.Unmarshal(<-done, &answer); err != nil || len(answer.Results) != 2 {
		t.Fatal(err, answer)
	}
	if !answer.Results[0].OK || answer.Results[0].ID != 7 || answer.Results[1].OK || answer.Results[1].ID != 8 || !strings.Contains(answer.Results[1].Error, "not connected") {
		t.Fatal(answer.Results)
	}
}

func TestCalibrationOfAProfile(t *testing.T) {
	for _, c := range []struct{ profile, want string }{
		{`{}`, calibrationNone},
		{`{"calibration_id":null}`, calibrationNone},
		{`{"calibration_id":4,"calibration_stale":false}`, calibrationDone},
		{`{"calibration_id":4,"calibration_stale":true}`, calibrationOutdated},
	} {
		if got := calibrationOf(shareProfile(t, c.profile)); got != c.want {
			t.Fatal(c.profile, got, c.want)
		}
	}
}

func TestASaveRecordsTheModelsItDeletedFromANode(t *testing.T) {
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}}
	o := Operations{Store: f}
	before := NodeConfig{Entries: json.RawMessage(`[{"model_name":"keep"},{"model_name":"gone"},{"model_name":"also-gone"}]`)}

	o.excludeDeletedModels(context.Background(), 7, before, []ConfigEntry{{Model: "keep"}, {Model: "new"}}, []string{"announced", "keep", "new"}, nil)

	if !slices.Equal(f.excluded, []string{"7/also-gone", "7/announced", "7/gone"}) {
		t.Fatal("the models that the save deleted or that the worker announced without an entry are recorded", f.excluded)
	}
	if !slices.Equal(f.audits, []string{"provider.model_deleted/7/also-gone", "provider.model_deleted/7/announced", "provider.model_deleted/7/gone"}) {
		t.Fatal("each deleted model is written to the audit log", f.audits)
	}
	if !slices.Equal(f.lifted, []string{"7/new"}) {
		t.Fatal("a model that the save connected again is no longer deleted", f.lifted)
	}
}

func TestShareAddRefusesTooManyTargets(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, _ := coldPeer(t, r)
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})
	targets := make([]string, maxShareTargets+1)
	for i := range targets {
		targets[i] = fmt.Sprint(100 + i)
	}
	if w := call("node_config/share_add", `{"provider_id":3,"model":"m","targets":[`+strings.Join(targets, ",")+`]}`); w.Code != 422 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestShareRemoveWithDisconnectOfANodeThatDoesNotShareYetOnlyExcludesIt(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, _ := coldPeer(t, r)
	// The row said "pending" when the admin looked. The server decides from the state that it reads now.
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, providers: []shareProvider{{ID: 7, Name: "n", Platform: "cuda"}}}
	call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})

	w := call("node_config/share_remove", `{"provider_id":3,"model":"m","target":7,"disconnect":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"disconnected":false`) || f.set[7] != "excluded" {
		t.Fatal(w.Code, w.Body, f.set)
	}
}

func shareWorkerCommand(t *testing.T, ctx context.Context, peer *websocket.Conn, action string) operatorCommand {
	t.Helper()
	var cmd operatorCommand
	if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
		t.Fatal(cmd, err)
	}
	return cmd
}

func answerShareCommand(t *testing.T, ctx context.Context, peer *websocket.Conn, cmd operatorCommand) {
	t.Helper()
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"applied": true}}); err != nil {
		t.Fatal(err)
	}
}

// The worker takes the shorter configuration without touching its lanes. Without a command that stops them, the engine of a removed
// model keeps its GPU memory.
func TestRemovingAModelFromANodeStopsItsRunningLanes(t *testing.T) {
	for name, remove := range map[string]string{
		"the sharing":    `node_config/share_remove`,
		"the model list": `node_config/replace`,
	} {
		t.Run(name, func(t *testing.T) {
			r := NewRegistry(time.Minute)
			ctx, peer := coldPeer(t, r)
			announceResident(t, ctx, peer, r)
			r.mu.Lock()
			r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true, "delete_lane": true}
			r.mu.Unlock()
			f := &shareFixture{laneOpsFixture: &laneOpsFixture{events: make(chan unloadEvent, 8)}, states: map[int64]string{7: "shared"}, providers: []shareProvider{{ID: 7, Name: "n", Platform: "cuda"}},
				targetCfg: `[{"model_name":"resident","capability":{},"overrides":{}},{"model_name":"keep","capability":{},"overrides":{}}]`}
			call := operatorRequest(ctx, Operations{Registry: r, Store: f, Secret: "ops"})
			body := `{"provider_id":3,"model":"resident","target":7,"disconnect":true}`
			if remove == "node_config/replace" {
				body = `{"provider_id":7,"expected_revision":2,"entries":[{"model_name":"keep"}]}`
			}
			done := make(chan int, 1)
			go func() { done <- call(remove, body).Code }()
			answerShareCommand(t, ctx, peer, shareWorkerCommand(t, ctx, peer, "validate_node_config"))
			answerShareCommand(t, ctx, peer, shareWorkerCommand(t, ctx, peer, "sync_node_config"))
			stop := shareWorkerCommand(t, ctx, peer, "delete_lane")
			if stop.Params["lane_id"] != "main" || stop.Params["expected_model"] != "resident" {
				t.Fatal("the lane of the removed model is stopped, and only if it still serves that model", stop.Params)
			}
			answerShareCommand(t, ctx, peer, stop)
			if code := <-done; code != 200 {
				t.Fatal(code)
			}
		})
	}
}

// The save of a shorter list and the record that the model was deleted are one decision. The automatic sharing may not connect the
// model again in between, while the worker takes its time to answer the synchronization.
func TestAutomaticSharingWaitsForTheRecordOfADeletedModel(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true, "delete_lane": true}
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia","devices":[{"memory_total_mb":24000,"extra":{"index":0}},{"memory_total_mb":24000,"extra":{"index":1}}]}`)
	r.mu.Unlock()
	// The list of the nodes is read after the save: the node has no settings for the model any more, and nobody recorded the removal yet.
	f := &shareFixture{laneOpsFixture: &laneOpsFixture{}, source: shareSource{Platform: "cuda", Profile: shareProfile(t, calibratedTP2)},
		providers: []shareProvider{{ID: 7, Name: "n", Platform: "cuda"}}, targetCfg: `[{"model_name":"m","capability":{},"overrides":{}}]`}
	o := Operations{Registry: r, Store: f, Secret: "ops"}
	call := operatorRequest(ctx, o)
	saved := make(chan int, 1)
	go func() {
		saved <- call("node_config/replace", `{"provider_id":7,"expected_revision":2,"entries":[]}`).Code
	}()
	sync := shareWorkerCommand(t, ctx, peer, "sync_node_config")

	passed := make(chan struct{})
	go func() { o.AutoShare(ctx, shareScope{All: true}); close(passed) }()
	next := make(chan operatorCommand, 1)
	go func() {
		var cmd operatorCommand
		if wsjson.Read(ctx, peer, &cmd) == nil {
			next <- cmd
		}
	}()
	select {
	case <-passed:
		t.Fatal("the pass ended before the save recorded the deleted model")
	case cmd := <-next:
		t.Fatal("the automatic sharing talked to the worker before the save recorded the deleted model", cmd.Action)
	case <-time.After(300 * time.Millisecond):
	}

	answerShareCommand(t, ctx, peer, sync)
	if code := <-saved; code != 200 {
		t.Fatal(code)
	}
	select {
	case <-passed:
	case <-time.After(3 * time.Second):
		t.Fatal("the pass did not continue after the save")
	}
	select {
	case cmd := <-next:
		t.Fatal("the model that the admin deleted is connected again", cmd.Action)
	default:
	}
	if len(f.set) != 0 {
		t.Fatal(f.set)
	}
}
