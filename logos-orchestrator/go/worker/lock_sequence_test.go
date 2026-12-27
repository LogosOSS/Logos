package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type queuedWakeStore struct {
	wantedRestore
	held    []restoreLock
	checked int
}

func (q *queuedWakeStore) captureLocked(_ context.Context, _ int64, lanes []coldLane, retry map[string]time.Time) (*restoreWork, *lockSnapshot, error) {
	job := prepareLocked(q.held, lanes, nil, retry, time.Now())
	return job, &lockSnapshot{held: q.held, revisions: map[string]lockRevision{"target": {14, true}}}, nil
}

func (q *queuedWakeStore) restoreStillHeld(_ context.Context, provider int64, j *restoreWork) (bool, error) {
	if provider != 7 || j.lock != "target" || j.id != "target" || j.command != "wake_lane" || j.revision != 14 {
		return false, nil
	}
	q.checked++
	return reflect.DeepEqual(q.held[0].record[j.id]["lane_config"], j.config), nil
}

func TestQueuedWarmLockSequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := residentFixture()
		target := lockedSleeper("target", "0")
		f["lanes"] = append(f["lanes"].([]any), target)
		r, s, _ := residentRegistry(t, f)
		r.planner.mode = "simple"
		target["lane_config"].(map[string]any)["vllm_config"] = map[string]any{"tensor_parallel_size": 1, "enable_sleep_mode": true}
		r.warmQueue = nil
		ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
		defer stop()
		s.Runtime = coldRuntime(t, f)
		s.residency.observe(s, time.Now())
		s.life = ctx
		s.pending = make(map[string]pendingCommand)
		s.writing = make(chan struct{}, 1)
		store := &queuedWakeStore{held: []restoreLock{{"target", 14, map[string]map[string]any{}}}}
		store.coldGuardsFunc = func(_ context.Context, _ int64, _, lane string, _ bool) (bool, error) { return lane == "main", nil }
		r.ColdGuards = store
		r.reconcileLockedLanes(s)
		if s.residency.mutating() {
			t.Fatal("unfunded wake consumed reservation")
		}
		raw, err := json.Marshal(store.held[0].record)
		if err != nil {
			t.Fatal(err)
		}
		store.held[0].record = nil
		if err := json.Unmarshal(raw, &store.held[0].record); err != nil {
			t.Fatal(err)
		}
		if store.held[0].record["target"]["sleeping"] != true {
			t.Fatal("missing recorded sleeper")
		}
		record := store.held[0].record["target"]["lane_config"].(map[string]any)
		record["gpu_devices"] = "1"
		if ok, _ := r.targetAllowed(ctx, s, "org/model", "target", "wake_lane"); ok {
			t.Fatal("accepted a different recorded GPU assignment")
		}
		record["gpu_devices"] = "0"
		store.checked = 0
		h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
		peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
		if err != nil {
			t.Fatal(err)
		}
		defer peer.CloseNow()
		defer s.conn.CloseNow()
		out := make(chan *WarmLease, 1)
		go func() { l, _ := r.AcquireWarm(ctx, []int64{7}, "org/model", 1); out <- l }()
		synctest.Wait()
		r.mu.Lock()
		r.residencyCycle(s, time.Now())
		r.mu.Unlock()
		step := func(op, lane string) {
			t.Helper()
			var msg struct {
				ID     string `json:"cmd_id"`
				Action string
				Params map[string]any
			}
			if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != op || msg.Params["lane_id"] != lane {
				t.Fatal(msg, err)
			}
			if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: true}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(out) > 0 {
				t.Fatal("released waiter on ACK")
			}
		}
		step("sleep_lane", "main")
		victim := f["lanes"].([]any)[0].(map[string]any)
		victim["runtime_state"], victim["sleep_state"] = "sleeping", "sleeping"
		devices := f["devices"].(map[string]any)
		devices["free_memory_mb"] = 22000
		devices["devices"].([]any)[0].(map[string]any)["memory_free_mb"] = 22000
		if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
			t.Fatal(err)
		}
		step("wake_lane", "target")
		target["runtime_state"], target["sleep_state"] = "loaded", "awake"
		if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		lease := <-out
		if lease == nil || lease.Lane != "target" || s.cold != nil || s.residency.mutating() {
			t.Fatal("waiting request never received confirmed locked lane")
		}
		lease.Release()
		if store.checked != 3 {
			t.Fatalf("expected two checks during reclaim and one before wake, got %d", store.checked)
		}
	})
}
