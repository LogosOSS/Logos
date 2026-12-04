package capacity

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestLaneAttributionAndQuietObservations(t *testing.T) {
	snapshot := json.RawMessage(`{"logosnode":{"providers":{"1":{"runtime":{"session_id":"abc","observed_at":"2026-07-26T14:00:00Z","online":true},"models":{"7":{"loaded":true,"model_name":"Q","active":4,"active_by_api_key":{"10":2},"queue_depth":2,"queued_by_api_key":{"10":1},"engine_lanes":[{"runtime_state":"running","requests_running":2,"queue_waiting":2}],"admission":{"can_admit":true,"batch_limit":3}}}},"2":{"models":{"8":{"loaded":true,"active":1,"max_capacity":2}}}}}}`)
	now, _ := time.Parse(time.RFC3339, "2026-07-26T14:00:10Z")
	opts := Options{Lane: map[Deployment]bool{{"1", "7"}: true}, Now: now, MaxAge: 30 * time.Second, OwnKey: "10"}
	measured, err := Parse(snapshot, opts)
	if err != nil || !measured.OK || measured.BusySlots != 4 || measured.OwnSlots != 2 || measured.QueueTotal != 4 || measured.AvailableSlots != 0 || !measured.Saturated() {
		t.Fatal(measured, err)
	}
	opts.DiscountOwn = true
	adjusted, err := Parse(snapshot, opts)
	if err != nil || adjusted.BusySlots != 2 || adjusted.QueueTotal != 3 || len(adjusted.Observations) != 1 {
		t.Fatal(adjusted, err)
	}
	opts.Now = now.Add(time.Minute)
	stale, err := Parse(snapshot, opts)
	if err != nil || stale.OK || stale.Load != 1 {
		t.Fatal(stale, err)
	}
	if ok, _ := stale.Start(0, 0, 10, 0.6); ok {
		t.Fatal("stale capacity admitted work")
	}
	if pause, _ := stale.Pause(0.9); !pause {
		t.Fatal("stale capacity kept running work")
	}
	if resume, _ := stale.Resume(0.6); resume {
		t.Fatal("stale capacity resumed work")
	}
}
func TestLegacyAttributionAndAdmission(t *testing.T) {
	snapshot := json.RawMessage(`{"logosnode":{"providers":{"1":{"models":{"1":{"loaded":true,"model_name":"A","active":10,"max_capacity":20,"scheduler_signals":{"requests_running_current":8,"gpu_cache_usage_percent_max":95},"active_by_api_key":{"15":3}},"2":{"loaded":true,"model_name":"B","lane_parallel":5,"active":0}}}}}}`)
	opts := Options{Lane: map[Deployment]bool{{"1", "1"}: true, {"1", "2"}: true}, OwnKey: "15", DiscountOwn: true}
	result, err := Parse(snapshot, opts)
	if err != nil || result.Load != 0.35 || result.OwnSlots != 3 || result.BusySlots != 7 || result.CachePressure != 0.95 || result.Dynamic {
		t.Fatal(result, err)
	}
	for _, test := range []struct {
		running, paused, cap int
		want                 string
	}{{0, 0, 3, "the model's KV cache is 95% full"}, {1, 1, 2, "at the parallel-session ceiling (2/2)"}, {0, 0, 0, "the parallel ceiling is set to zero"}} {
		if ok, reason := result.Start(test.running, test.paused, test.cap, 0.6); ok || reason != test.want {
			t.Fatal(ok, reason)
		}
	}
	if ok, _ := result.Resume(.6); !ok {
		t.Fatal("legacy work should resume below the threshold")
	}
	if pause, _ := result.Pause(.8); pause {
		t.Fatal("paused below threshold")
	}
	opts.Lane = map[Deployment]bool{}
	empty, err := Parse(snapshot, opts)
	if err != nil || empty.Reclaimable || empty.Load != 1 {
		t.Fatal(empty, err)
	}
}

// The comparison driver replays every snapshot from the Python capacity suites
// through the same public Go parser used by both kinds of agent process.
func TestPythonReference(t *testing.T) {
	path := os.Getenv("LOGOS_AGENT_CAPACITY_REFERENCE")
	if path == "" {
		t.Skip("run benchmarks/agent_worker_api/capacity_parity.py for the cross-runtime contract")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows := bufio.NewScanner(f)
	tested := 0
	for rows.Scan() {
		tested++
		var v struct {
			Payload                json.RawMessage
			Lane                   [][2]string
			Ours                   map[string]int
			Key                    string
			Discount               bool
			Now                    time.Time
			Age                    float64
			Result                 Reading
			Start, Pause, Resume   json.RawMessage
			StartBelow, PauseAbove float64
		}
		if err := json.Unmarshal(rows.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		var lane map[Deployment]bool
		if v.Lane != nil {
			lane = map[Deployment]bool{}
			for _, p := range v.Lane {
				lane[Deployment{p[0], p[1]}] = true
			}
		}
		r, err := Parse(v.Payload, Options{lane, v.Key, v.Ours, v.Discount, time.Duration(v.Age * 1e9), v.Now})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(r.Samples, v.Result.Samples) || !slices.Equal(r.Observations, v.Result.Observations) {
			t.Fatalf("observation mismatch at sample %d", tested)
		}
		r.Samples, r.Observations = v.Result.Samples, v.Result.Observations
		if !reflect.DeepEqual(r, v.Result) {
			t.Fatalf("sample %d: want %+v, got %+v", tested, v.Result, r)
		}
		check := func(expected json.RawMessage, ok bool, detail string) {
			out, _ := json.Marshal([]any{ok, detail})
			var want, got []any
			json.Unmarshal(expected, &want)
			json.Unmarshal(out, &got)
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("sample %d: want %v, got %v", tested, want, got)
			}
		}
		ok, detail := r.Start(1, 0, 2, v.StartBelow)
		check(v.Start, ok, detail)
		ok, detail = r.Pause(v.PauseAbove)
		check(v.Pause, ok, detail)
		ok, detail = r.Resume(v.StartBelow)
		check(v.Resume, ok, detail)
	}
	if rows.Err() != nil || tested == 0 {
		t.Fatal(tested, rows.Err())
	}
	t.Logf("%d readings and %d start/pause/resume decisions matched", tested, 3*tested)
}
