package worker

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func placementPeer(t *testing.T, ctx context.Context, s *session) *websocket.Conn {
	t.Helper()
	s.life = ctx
	s.pending = map[string]pendingCommand{}
	s.writing = make(chan struct{}, 1)
	h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
	peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
	if err != nil {
		t.Fatal(err)
	}
	return peer
}

type placementCommand struct {
	ID     string `json:"cmd_id"`
	Action string
	Params map[string]any
}

func TestDemandRechecksPublishedCapacityAcrossTwoGPUs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := residentFixture()
		const hostMB, offloadMB = 96000, 40000 - 500
		host := f["host_memory"].(map[string]any)
		host["available_mb"] = hostMB
		f["gpu_devices"] = "0,1"
		devices := f["devices"].(map[string]any)
		devices["free_memory_mb"] = 11000
		var gpus, lanes []any
		profiles := f["model_profiles"].(map[string]any)
		for i, name := range []string{"left", "right"} {
			gpus = append(gpus, map[string]any{"memory_total_mb": 48000, "memory_free_mb": 5500, "extra": map[string]int{"index": i}})
			lanes = append(lanes, map[string]any{"lane_id": name, "model": name, "runtime_state": "loaded", "sleep_state": "awake", "sleep_mode_enabled": true, "effective_vram_mb": 40000, "gpu_devices": strconv.Itoa(i)})
			profiles[name] = map[string]any{"engine": "vllm", "sleeping_residual_mb": 500}
		}
		devices["devices"], f["lanes"] = gpus, lanes
		target := profiles["org/model"].(map[string]any)
		target["loaded_vram_mb"], target["tensor_parallel_size"] = 80000, 2
		r, s, now := residentRegistry(t, f)
		r.coldApply = false
		r.planner.mode = "demand"
		ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
		defer stop()
		peer := placementPeer(t, ctx, s)
		defer peer.CloseNow()
		defer s.conn.CloseNow()
		// Start exactly one pass. No timer or live waiter goroutine should
		// be needed to release the next device and queue the target load.
		r.mu.Lock()
		r.residencyCycle(s, now)
		r.mu.Unlock()
		for i := range 2 {
			var msg placementCommand
			if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != "sleep_lane" {
				t.Fatalf("step %d: %s (%v)", i, msg.Action, err)
			}
			if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: true}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if len(s.pending) > 0 || s.cold != nil || !s.residency.mutating() {
				t.Fatal("advanced without published capacity")
			}
			for j, row := range lanes {
				l := row.(map[string]any)
				if l["lane_id"] != msg.Params["lane_id"] {
					continue
				}
				l["runtime_state"], l["sleep_state"], l["effective_vram_mb"] = "sleeping", "sleeping", 500
				gpus[j].(map[string]any)["memory_free_mb"] = 45000
			}
			devices["free_memory_mb"] = 11000 + (i+1)*offloadMB
			host["available_mb"] = hostMB - (i+1)*offloadMB
			if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		var load placementCommand
		if err := wsjson.Read(ctx, peer, &load); err != nil || load.Action != "add_lane" || load.Params["model"] != "org/model" {
			t.Fatalf("target load %s (%v)", load.Action, err)
		}
		stop()
		synctest.Wait()
	})
}

func TestSleepWaitsForMemoryBeforeAnotherRelease(t *testing.T) {
	for _, scenario := range []string{"flag only", "lane only", "device only"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := residentFixture()
				// Either resident can free the necessary capacity on its own.
				main := f["lanes"].([]any)[0].(map[string]any)
				other := maps.Clone(main)
				other["lane_id"] = "second"
				f["lanes"] = []any{main, other}
				devices := f["devices"].(map[string]any)
				gpu := devices["devices"].([]any)[0].(map[string]any)
				gpu["memory_total_mb"] = 48000
				f["startup_gmu_by_model"].(map[string]any)["org/model"].(map[string]any)["gpu_memory_utilization"] = .4
				setFree := func(mb int) {
					devices["free_memory_mb"], gpu["memory_free_mb"] = mb, mb
				}
				setFree(8000)
				r, s, now := residentRegistry(t, f)
				r.coldApply = false
				r.planner.mode = "demand"
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				peer := placementPeer(t, ctx, s)
				defer peer.CloseNow()
				defer s.conn.CloseNow()
				r.mu.Lock()
				r.residencyCycle(s, now)
				r.mu.Unlock()
				var msg placementCommand
				if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != "sleep_lane" || msg.Params["lane_id"] != "main" {
					t.Fatalf("first action %s %v (%v)", msg.Action, msg.Params, err)
				}
				if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: true}); err != nil {
					t.Fatal(err)
				}
				main["runtime_state"], main["sleep_state"] = "sleeping", "sleeping"
				if scenario == "lane only" {
					main["effective_vram_mb"] = 1000
				}
				if scenario == "device only" {
					setFree(8300)
				}
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if len(s.pending) > 0 || s.cold != nil || s.residency.mutating() {
					t.Fatal("started another release without confirmed capacity")
				}
				main["effective_vram_mb"] = 1000
				setFree(27000)
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
					t.Fatal(err)
				}
				r.mu.Lock()
				r.dispatchWarm("org/model")
				r.mu.Unlock()
				if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != "add_lane" {
					t.Fatalf("expected a direct load, got %s (%v)", msg.Action, err)
				}
				cancel()
				synctest.Wait()
			})
		})
	}
}

func TestDemandStopsAfterOneFollowupDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := residentFixture()
		main := f["lanes"].([]any)[0].(map[string]any)
		main["sleep_mode_enabled"], main["sleep_state"], main["effective_vram_mb"] = false, "unsupported", 7200
		var lanes []any
		for _, id := range []string{"a", "b", "c"} {
			lane := maps.Clone(main)
			lane["lane_id"] = id
			lanes = append(lanes, lane)
		}
		f["lanes"] = lanes
		devices := f["devices"].(map[string]any)
		gpu := devices["devices"].([]any)[0].(map[string]any)
		gpu["memory_total_mb"] = 25000
		r, s, now := residentRegistry(t, f)
		r.planner.mode, r.planner.eviction.v2, r.coldApply = "demand", true, false
		r.warmQueue["org/model"][0].arrived = now.Add(-time.Hour)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		peer := placementPeer(t, ctx, s)
		defer peer.CloseNow()
		defer s.conn.CloseNow()
		status := func(free int) {
			t.Helper()
			devices["free_memory_mb"], gpu["memory_free_mb"] = free, free
			if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		r.mu.Lock()
		r.residencyCycle(s, now)
		r.mu.Unlock()
		// The initial 3000 MiB plus two releases are enough. Inventory
		// updates immediately, but the memory gauge lags by one release.
		for i, free := range []int{3001, 10200} {
			var msg placementCommand
			if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != "delete_lane" || msg.Params["lane_id"] != lanes[i].(map[string]any)["lane_id"] {
				t.Fatalf("step %d: %+v (%v)", i, msg, err)
			}
			if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: true}); err != nil {
				t.Fatal(err)
			}
			f["lanes"] = lanes[i+1:]
			status(free)
		}
		status(17400)
		r.mu.Lock()
		r.dispatchWarm("org/model")
		r.mu.Unlock()
		var msg placementCommand
		if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != "add_lane" || msg.Params["model"] != "org/model" {
			t.Fatalf("expected target load, got %s %+v (%v)", msg.Action, msg.Params, err)
		}
		cancel()
		synctest.Wait()
	})
}
