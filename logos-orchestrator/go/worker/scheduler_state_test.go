package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type placementRows []placementRow

func (r placementRows) placements(context.Context) ([]placementRow, error) { return r, nil }
func TestSchedulerStateOccupancyTracksKeyAndPreservesMissingSignals(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", " LRU ")
	r := NewRegistry(time.Minute)
	t.Setenv("LOGOS_RESIDENCY_POLICY", "simple")
	name := "sim/model"
	id := int64(7)
	rows := placementRows{{provider: 4, name: "gpu", model: &id, modelName: &name, reserved: true}}
	snapshot := map[string]json.RawMessage{
		"timestamp": json.RawMessage(`"2026-01-02T03:04:05Z"`),
		"lanes":     json.RawMessage(`[{"lane_id":"one","model":"sim/model","runtime_state":"loaded","num_parallel":2,"backend_metrics":{"requests_running":1,"queue_waiting":0}},{"lane_id":"two","model":"sim/model","runtime_state":"loaded","num_parallel":3,"backend_metrics":{}}]`),
	}
	s := &session{Snapshot: Snapshot{ID: "fresh", Heartbeat: time.Now(), HasStatus: true, Provider: 4, Runtime: snapshot}}
	s.warm.observe(snapshot)
	r.sessions[4] = s
	first := r.Track("a", id, 4, 91, 5)
	first.Start(4)
	second := r.Track("b", id, 4, 92, 5)
	handler := &SchedulerState{Registry: r, Store: rows, Secret: "test-secret"}
	mux := http.NewServeMux()
	handler.Routes(mux)
	call := func(auth bool) (int, map[string]any) {
		q := httptest.NewRequest("GET", "/logosdb/scheduler_state", nil)
		if auth {
			q.Header.Set("Authorization", "Bearer test-secret")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, q)
		var body map[string]any
		if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
			t.Fatal(e)
		}
		return w.Code, body
	}
	if code, b := call(false); code != 401 && code != 403 || b["logosnode"] != nil {
		t.Fatal(code, b)
	}
	code, b := call(true)
	if code != 200 || b["residency_policy"] != "lru" || b["queue_total"] != 1.0 {
		t.Fatal(code, b)
	}
	tree := b["logosnode"].(map[string]any)
	if len(tree["tracked_requests"].(map[string]any)) != 2 {
		t.Fatal(tree)
	}
	provider := tree["providers"].(map[string]any)["4"].(map[string]any)
	model := provider["models"].(map[string]any)["7"].(map[string]any)
	engines := model["engine_lanes"].([]any)
	if model["benchmark_reserved"] != true || model["lane_parallel"] != 5.0 || model["active_by_api_key"].(map[string]any)["91"] != 1.0 || model["queued_by_api_key"].(map[string]any)["92"] != 1.0 || engines[1].(map[string]any)["requests_running"] != nil {
		t.Fatal(model)
	}
	first.Finish()
	second.Finish()
	_, b = call(true)
	if b["queue_total"] != 0.0 || len(b["logosnode"].(map[string]any)["tracked_requests"].(map[string]any)) != 0 {
		t.Fatal(b)
	}
}
