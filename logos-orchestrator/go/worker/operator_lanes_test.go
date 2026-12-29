package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type unloadEvent struct {
	stamp float64
	add   bool
}
type laneOpsFixture struct {
	operatorFixture
	events chan unloadEvent
}

func (s *laneOpsFixture) LaneHolds(context.Context, int64) ([]LaneHold, error) { return nil, nil }
func (s *laneOpsFixture) excludeModel(context.Context, int64, string, *int64) (bool, error) {
	return false, nil
}
func (s *laneOpsFixture) audit(context.Context, string, int64, *int64, map[string]any) error {
	return nil
}
func (s *laneOpsFixture) liftExclusion(context.Context, int64, string) error { return nil }
func (s *laneOpsFixture) MarkUnload(_ context.Context, _ int64, _ string, n float64, add bool) error {
	s.events <- unloadEvent{n, add}
	return nil
}

func TestTimedOutOperatorUnloadSettlesOnlyItsLateRefusal(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	store := &laneOpsFixture{events: make(chan unloadEvent, 4)}
	o := Operations{Registry: r, Store: store}
	var s *session
	for s == nil && ctx.Err() == nil {
		s, _ = o.opSession(7)
		if s == nil {
			time.Sleep(time.Millisecond)
		}
	}
	if s == nil {
		t.Fatal(ctx.Err())
	}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := o.unload(request, s, "main", nil); done <- e }()
	var cmd struct {
		Action string
		ID     string `json:"cmd_id"`
	}
	if e := wsjson.Read(ctx, peer, &cmd); e != nil || cmd.Action != "delete_lane" {
		t.Fatal(cmd, e)
	}
	mark := <-store.events
	cancel()
	if e := <-done; !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
	select {
	case e := <-store.events:
		t.Fatalf("uncertain outcome cleared: %+v", e)
	default:
	}
	if e := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"ok": false, "error": "lane is calibrating"}}); e != nil {
		t.Fatal(e)
	}
	select {
	case settled := <-store.events:
		if !mark.add || settled.add || mark.stamp != settled.stamp {
			t.Fatal(mark, settled)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestManualDrainWaitsForRuntimeAndReopensAfterTimeout(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	f := residentFixture()
	send := func(value any) {
		t.Helper()
		if e := wsjson.Write(ctx, peer, value); e != nil {
			t.Fatal(e)
		}
	}
	send(map[string]any{"type": "status", "runtime": f})
	o := Operations{Registry: r, Store: &laneOpsFixture{events: make(chan unloadEvent, 4)}}
	var s *session
	for ctx.Err() == nil {
		r.mu.Lock()
		s = r.sessions[7]
		ready := s != nil && len(s.residency.rows) == 1
		if ready {
			s.warm.active["main"] = 1
		}
		r.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if s == nil {
		t.Fatal(ctx.Err())
	}
	request, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	code, _ := o.drain(request, s, "main")
	cancel()
	if code != 409 {
		t.Fatalf("busy lane returned %d", code)
	}
	r.mu.Lock()
	if s.residency.blocked("main") {
		t.Fatal("timed-out drain left lane blocked")
	}
	s.warm.active["main"] = 0
	r.mu.Unlock()
	done := make(chan int, 1)
	go func() { code, _ := o.drain(ctx, s, "main"); done <- code }()
	var cmd struct {
		Action string
		ID     string `json:"cmd_id"`
	}
	if e := wsjson.Read(ctx, peer, &cmd); e != nil || cmd.Action != "sleep_lane" {
		t.Fatal(cmd, e)
	}
	send(map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true})
	select {
	case code := <-done:
		t.Fatalf("drain complete at command ACK: %d", code)
	case <-time.After(15 * time.Millisecond):
	}
	l := f["lanes"].([]any)[0].(map[string]any)
	l["runtime_state"], l["sleep_state"] = "sleeping", "sleeping"
	send(map[string]any{"type": "status", "runtime": f})
	select {
	case code := <-done:
		if code != 200 {
			t.Fatal(code)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestNightlyProposerMustUseIndependentReadyHardware(t *testing.T) {
	f := residentFixture()
	device := func(id string) map[string]any {
		return map[string]any{"devices": []any{map[string]any{"kind": "nvidia", "device_id": id}}}
	}
	f["devices"] = device("GPU-a")
	r, s, _ := residentRegistry(t, f)
	s.Worker = "candidate"
	if r.CanProposeNightly(7, 7, "resident") || r.CanProposeNightly(8, 7, "absent") {
		t.Fatal("accepted excluded node or absent model")
	}
	other := &session{Snapshot: Snapshot{Provider: 8, Worker: "another", Runtime: coldRuntime(t, map[string]any{"devices": device("GPU-a")})}}
	r.sessions[8] = other
	if r.CanProposeNightly(8, 7, "resident") {
		t.Fatal("shared device")
	}
	other.Runtime = coldRuntime(t, map[string]any{"devices": device("GPU-b")})
	if !r.CanProposeNightly(8, 7, "resident") {
		t.Fatal("independent proposer rejected")
	}
	other.Worker = s.Worker
	if r.CanProposeNightly(8, 7, "resident") {
		t.Fatal("shared worker")
	}
	other.Worker = "another"
	f["node_health"] = map[string]bool{"healthy": false}
	s.Runtime = coldRuntime(t, f)
	if r.CanProposeNightly(8, 7, "resident") {
		t.Fatal("unhealthy proposer")
	}
	delete(f, "node_health")
	f["lanes"].([]any)[0].(map[string]any)["sleep_state"] = "sleeping"
	s.Runtime = coldRuntime(t, f)
	if r.CanProposeNightly(8, 7, "resident") {
		t.Fatal("sleeping proposer")
	}
}

func TestOperatorLaneRequestsForwardOnlyEligibleCommands(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	o := Operations{Registry: r, Store: &laneOpsFixture{events: make(chan unloadEvent, 4)}, Secret: "ops"}
	call := func(action, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		q := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader(body))
		q.Header.Set("Authorization", "Bearer ops")
		o.laneCall(w, q, action)
		return w
	}
	announceResident(t, ctx, peer, r)
	for body, code := range map[string]int{`{}`: 422, `{"provider_id":77,"lane_id":"main"}`: 503, `{"provider_id":7,"lane_id":"missing"}`: 404} {
		if w := call("sleep_lane", body); w.Code != code {
			t.Fatal(body, w.Code, w.Body)
		}
	}
	for _, action := range []string{"sleep_lane", "wake_lane", "delete_lane"} {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- call(action, `{"provider_id":7,"lane_id":"main"}`) }()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action || cmd.Params["lane_id"] != "main" {
			t.Fatal(cmd, err)
		}
		if action == "sleep_lane" && (cmd.Params["level"] != 1.0 || cmd.Params["mode"] != "wait") {
			t.Fatal(cmd)
		}
		ok := action != "wake_lane"
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": ok, "result": map[string]any{"ok": ok}, "error": "busy"}); err != nil {
			t.Fatal(err)
		}
		w := <-done
		if ok && (w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`)) || !ok && (w.Code != 502 || !strings.Contains(w.Body.String(), "busy")) {
			t.Fatal(action, w.Code, w.Body)
		}
	}
}

func TestCompatibilityDiagnosticsRequireAWorkerObject(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	d := Diagnostics{Registry: r}
	if got := d.checkCompatibility(ctx, 8, "fixture"); got["ok"] != false || got["error"] != "Worker not connected" {
		t.Fatal(got)
	}
	announceResident(t, ctx, peer, r)
	for kind, reply := range map[string]any{"list": []any{}, "bool": true, "number": 3, "str": "bad", "object": map[string]any{"ok": true, "model": "fixture"}} {
		done := make(chan map[string]any, 1)
		go func() { done <- d.checkCompatibility(ctx, 7, "fixture") }()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "run_compatibility_precheck" || cmd.Params["model"] != "fixture" {
			t.Fatal(cmd, err)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": reply}); err != nil {
			t.Fatal(err)
		}
		got := <-done
		if kind == "object" {
			if got["ok"] != true || got["model"] != "fixture" || got["provider_id"] != int64(7) {
				t.Fatal(got)
			}
		} else if got["ok"] != false || got["error"] != "Worker returned an unexpected response type: "+kind {
			t.Fatal(got)
		}
	}
}

type operatorCommand struct {
	Action string
	ID     string `json:"cmd_id"`
	Params map[string]any
}

func announceResident(t *testing.T, ctx context.Context, peer *websocket.Conn, r *Registry) {
	t.Helper()
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": residentFixture()}); err != nil {
		t.Fatal(err)
	}
	for !r.CanProposeNightly(9, 7, "resident") {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func operatorRequest(ctx context.Context, o Operations) func(string, string) *httptest.ResponseRecorder {
	m := http.NewServeMux()
	o.Routes(m)
	return func(action, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		q := httptest.NewRequestWithContext(ctx, "POST", "/internal/logosnode/"+action, strings.NewReader(body))
		q.Header.Set("Authorization", "Bearer ops")
		m.ServeHTTP(w, q)
		return w
	}
}

func TestOperatorCalibrationSelectsConfiguredModelAndConfirmsStop(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	call := operatorRequest(ctx, Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	t.Setenv("LOGOS_CALIB_SLEEP_LEVEL", "2")
	if w := call("retry_calibration", `{"provider_id":7}`); w.Code != 422 {
		t.Fatal(w.Code, w.Body)
	}
	if w := call("calibrate_uncalibrated", `{"provider_id":7,"model":"unlisted"}`); w.Code != 200 || !strings.Contains(w.Body.String(), "not configured") {
		t.Fatal(w.Code, w.Body)
	}
	for _, tc := range []struct{ path, action, expect string }{
		{"calibrate_uncalibrated", "start_calibration_session", `"count":1`},
		{"stop_calibration", "stop_calibration_session", `"was_active":true`},
	} {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- call(tc.path, `{"provider_id":7,"model":"org/model"}`) }()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != tc.action {
			t.Fatal(cmd, err)
		}
		if tc.path == "calibrate_uncalibrated" && (cmd.Params["sleep_level"] != 2.0 || cmd.Params["models"].([]any)[0] != "org/model") {
			t.Fatal(cmd)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"was_active": true, "current_model": "org/model"}}); err != nil {
			t.Fatal(err)
		}
		if w := <-done; w.Code != 200 || !strings.Contains(w.Body.String(), tc.expect) {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestManualLoadValidatesCacheAndReportsWorkerRefusal(t *testing.T) {
	t.Run("add_lane", func(t *testing.T) { checkManualLoadRefusal(t, false) })
	t.Run("apply_lanes", func(t *testing.T) { checkManualLoadRefusal(t, true) })
}

func checkManualLoadRefusal(t *testing.T, replace bool) {
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	r.coldApply = replace
	ctx, peer := coldPeer(t, r)
	call := operatorRequest(ctx, Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	for {
		r.mu.Lock()
		s := r.sessions[7]
		ready := s != nil && s.HasStatus && s.warm.healthy
		r.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	const add = `{"provider_id":7,"lane":{"model":"org/model","kv_cache_mib":1024}}`
	for _, size := range []string{"-1", "1.5", "2048"} {
		if w := call("lanes/add", strings.Replace(add, "1024", size, 1)); w.Code != 422 {
			t.Fatal(size, w.Code, w.Body)
		}
	}
	if w := call("lanes/add", add); w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	var cmd operatorCommand
	if err := wsjson.Read(ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	reply := map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": false, "error": "no free memory"}
	if replace {
		if cmd.Action != "apply_lanes" {
			t.Fatal(cmd)
		}
		result := map[string]any{"success": false, "errors": []string{"no free memory"}, "rolled_back": true}
		reply = map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": result}
	} else if cmd.Action != "add_lane" || cmd.Params["gpu_devices"] != "1,2" {
		t.Fatal(cmd)
	}
	if w := call("lanes/add", add); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	if err := wsjson.Write(ctx, peer, reply); err != nil {
		t.Fatal(err)
	}
	for {
		w := call("lanes/load_status", `{"provider_id":7,"model":"org/model"}`)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), `"status":"failed"`) && strings.Contains(w.Body.String(), "no free memory") {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err(), w.Body)
		case <-time.After(time.Millisecond):
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[7]; s == nil || s.cold != nil {
		t.Fatal("manual load left a reservation")
	}
}

func TestWorkerValidationPrecedesConfigurationSync(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	call := operatorRequest(ctx, Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	const replacement = `{"provider_id":7,"entries":[{"model_name":"demo"}],"expected_revision":2}`
	r.mu.Lock()
	r.sessions[7].actions = map[string]bool{"validate_node_config": true, "sync_node_config": true, "sync_node_settings": true}
	r.mu.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	command := func(action string, success bool) operatorCommand {
		t.Helper()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action {
			t.Fatal(cmd, err)
		}
		result := map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": success}
		if success {
			result["result"] = map[string]any{"applied": true, "restart_needed": []string{"gpu_poll_interval"}}
		} else {
			result["error"] = "demo: tp_size: unsupported (did you mean tp?)"
		}
		if err := wsjson.Write(ctx, peer, result); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	go func() { done <- call("node_config/replace", replacement) }()
	command("validate_node_config", false)
	w := <-done
	if w.Code != 400 || !strings.Contains(w.Body.String(), `"model":"demo"`) || !strings.Contains(w.Body.String(), `"key":"tp_size"`) || !strings.Contains(w.Body.String(), `"suggestion":"tp"`) {
		t.Fatal(w.Code, w.Body)
	}
	go func() { done <- call("node_config/replace", replacement) }()
	command("validate_node_config", true)
	sync := command("sync_node_config", true)
	if sync.Params["revision"] != 3.0 || sync.Params["entries"].([]any)[0].(map[string]any)["model_name"] != "demo" {
		t.Fatal(sync)
	}
	if w = <-done; w.Code != 200 || !strings.Contains(w.Body.String(), `"config_revision":3`) {
		t.Fatal(w.Code, w.Body)
	}
	go func() {
		done <- call("node_settings/replace", `{"provider_id":7,"settings":{"gpu_poll_interval":20},"expected_revision":0}`)
	}()
	sync = command("sync_node_settings", true)
	if sync.Params["revision"] != 1.0 || sync.Params["settings"].(map[string]any)["gpu_poll_interval"] != 20.0 {
		t.Fatal(sync)
	}
	if w = <-done; w.Code != 200 || !strings.Contains(w.Body.String(), `"applied":true`) || !strings.Contains(w.Body.String(), `"restart_needed":["gpu_poll_interval"]`) {
		t.Fatal(w.Code, w.Body)
	}
}

func TestMetalSettingsAreRefusedForAConnectedCUDAWorker(t *testing.T) {
	r := NewRegistry(time.Minute)
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	call := operatorRequest(ctx, Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	r.mu.Lock()
	r.sessions[7].Runtime["devices"] = json.RawMessage(`{"mode":"nvidia"}`)
	r.mu.Unlock()
	w := call("node_settings/replace", `{"provider_id":7,"settings":{"memory_fraction":0.8},"expected_revision":0}`)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "only a Metal worker") {
		t.Fatal(w.Code, w.Body)
	}
	if w = call("node_settings/replace", `{"provider_id":7,"settings":{"memory_fraction":1.5},"expected_revision":0}`); w.Code != 400 || !strings.Contains(w.Body.String(), "above 0") {
		t.Fatal("an invalid value is refused first", w.Code, w.Body)
	}
}

func TestMetalSettingValuesAreChecked(t *testing.T) {
	for key, cases := range map[string]map[string]bool{
		"memory_fraction":     {"0.5": false, "1": false, "0": true, "1.01": true, `"0.5"`: true},
		"use_paged_attention": {"true": false, "false": false, `"yes"`: true},
		"multimodal_mode":     {`"auto"`: false, `"text-only-compat"`: false, `"multimodal-native"`: false, `""`: true, `"x"`: true, "1": true},
	} {
		for raw, bad := range cases {
			if problems := settingProblems(map[string]json.RawMessage{key: json.RawMessage(raw)}); (len(problems) > 0) != bad {
				t.Fatal(key, raw, problems)
			}
		}
	}
}
