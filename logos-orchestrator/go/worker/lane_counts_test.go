package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const fullCountsFixture = `{"type":"status","calibrating":false,"configured_models":["x","y"],"runtime":{
 "timestamp":"sample","lifecycle_revision":13,"capacity":{"active_requests":5,"other":9007199254740993},
 "lanes":[{"lane_id":"b","model":"x","runtime_state":"loaded","active_requests":4,"backend_metrics":{"requests_running":2,"active_requests":123}},
 {"lane_id":"a","model":"y","runtime_state":"loaded","active_requests":1,"num_parallel":4,"extra":"x\u0026y"}]}}`

func countFrame(t testing.TB, u *laneUpdates, input string) Frame {
	t.Helper()
	var f Frame
	if err := json.Unmarshal([]byte(input), &f); err != nil {
		t.Fatal(err)
	}
	if err := u.expand(&f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestLaneCountsMatchCompleteReports(t *testing.T) {
	r := NewRegistry(time.Minute)
	s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop(ErrOffline)
	u := laneUpdates{enabled: true}
	base := countFrame(t, &u, fullCountsFixture)
	if err := r.receive(s, base); err != nil {
		t.Fatal(err)
	}
	prev := s.Runtime
	rows := s.residency.rows
	s.calibrating = true
	s.calibration.optimisticUntil = time.Now().Add(-time.Second)
	for i, n := range []int{15, 15, 0, 1} {
		s.warm.fresh["a"] = 1
		update := countFrame(t, &u, fmt.Sprintf(`{"type":"lane_counts","counts":{"a":%d,"b":0}}`, n))
		if err := r.receive(s, update); err != nil {
			t.Fatal(err)
		}
		if s.statuses != i+2 || s.calibrating || len(s.warm.fresh) != 0 || s.warm.lanes[0].running != 2 || s.warm.lanes[1].running != float64(n) || s.residency.ages["a"].busy != (n > 0) {
			t.Fatalf("incorrect status after count %d", n)
		}
		var expected session
		expected.Runtime = s.Runtime
		expected.observeStatus(nil, time.Now())
		if !reflect.DeepEqual(expected.residency.rows, s.residency.rows) || !reflect.DeepEqual(expected.warm.lanes, s.warm.lanes) || !reflect.DeepEqual(expected.warm.liveLanes, s.warm.liveLanes) {
			t.Fatalf("full report disagrees at count %d", n)
		}
		var cap struct {
			Active int `json:"active_requests"`
			Other  int64
		}
		if json.Unmarshal(s.Runtime["capacity"], &cap) != nil || cap.Active != n || cap.Other != 9007199254740993 || !strings.Contains(string(s.Runtime["lanes"]), `"active_requests":123`) || string(s.Runtime["timestamp"]) != `"sample"` || !reflect.DeepEqual(s.Configured, []string{"x", "y"}) {
			t.Fatal("unrelated status fields changed")
		}
	}
	if !strings.Contains(string(prev["lanes"]), `"active_requests":4`) || string(rows[0].Active) != "4" {
		t.Fatal("mutated published status")
	}
	countFrame(t, &u, `{"type":"status","runtime":{"lanes":[{"lane_id":"c"}],"capacity":{}}}`)
	last := countFrame(t, &u, `{"type":"lane_counts","counts":{"c":3}}`)
	if string(last.Runtime["capacity"]) != `{"active_requests":3}` || string(last.Runtime["lanes"]) != `[{"lane_id":"c","active_requests":3}]` {
		t.Fatal("retained previous lanes")
	}
}

func TestLaneCountsRejectUntrustedSnapshots(t *testing.T) {
	for _, tc := range []struct {
		enabled      bool
		base, counts string
	}{
		{false, fullCountsFixture, `{"a":1,"b":0}`},
		{true, "", `{"a":1,"b":0}`},
		{true, fullCountsFixture, `{"a":1}`},
		{true, fullCountsFixture, `{"a":1,"c":0}`},
		{true, fullCountsFixture, `{"a":-1,"b":1}`},
		{true, fullCountsFixture, `{"a":null,"b":1}`},
		{true, fullCountsFixture, `{"a":9223372036854775807,"b":1}`},
		{true, `{"type":"status","runtime":{"lanes":[{"lane_id":"a"},{"lane_id":"a"}]}}`, `{"a":1,"b":0}`},
	} {
		u := laneUpdates{enabled: tc.enabled}
		if tc.base != "" {
			countFrame(t, &u, tc.base)
		}
		var f Frame
		if json.Unmarshal([]byte(`{"type":"lane_counts","counts":`+tc.counts+`}`), &f) == nil && u.expand(&f) == nil {
			t.Fatalf("accepted counts %s", tc.counts)
		}
	}
}

func TestLaneCountsSession(t *testing.T) {
	r := NewRegistry(time.Minute)
	api := API{Registry: r, Identities: laneAuth{}, AllowInsecure: true}
	mux := http.NewServeMux()
	api.Routes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	token, err := r.Issue(Admission{Provider: 1})
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+nodePath+"session?token="+token, &websocket.DialOptions{Subprotocols: []string{laneCountsProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if conn.Subprotocol() != laneCountsProtocol {
		t.Fatal("no count protocol")
	}
	for _, msg := range []string{fullCountsFixture, `{"type":"lane_counts","counts":{"a":3,"b":0}}`, `{"type":"lane_counts","counts":{"a":0,"b":0}}`} {
		if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	for {
		snapshot, err := r.Snapshot(1)
		if err == nil && strings.Contains(string(snapshot.Runtime["capacity"]), `"active_requests":0`) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

// Model a stream of admissions/completions interleaved with full telemetry.
// Include JSON decoding, immutable snapshots, scheduler state and wakeups.
func BenchmarkLaneStatus(b *testing.B) {
	for _, n := range []int{1, 5, 10} {
		for _, every := range []int{1, 3, 32} {
			b.Run(fmt.Sprintf("lanes=%d/fullEvery=%d", n, every), func(b *testing.B) {
				r := NewRegistry(time.Minute)
				s, err := r.attach(b.Context(), nil, Admission{Provider: 1})
				if err != nil {
					b.Fatal(err)
				}
				defer s.stop(ErrOffline)
				u := laneUpdates{enabled: every > 1}
				var full, delta [2][]byte
				for active := range 2 {
					var lanes []any
					counts := map[string]int{}
					for i := range n {
						id := fmt.Sprintf("l%d", i)
						counts[id] = 0
						if i == 0 {
							counts[id] = active
						}
						lanes = append(lanes, map[string]any{"lane_id": id, "model": "x", "runtime_state": "loaded", "active_requests": counts[id], "backend_metrics": map[string]any{"requests_running": 0, "samples": strings.Repeat("x", 3600)}})
					}
					full[active], _ = json.Marshal(map[string]any{"type": "status", "runtime": map[string]any{"lanes": lanes, "capacity": map[string]int{"active_requests": active}}})
					delta[active], _ = json.Marshal(map[string]any{"type": "lane_counts", "counts": counts})
				}
				i, total := 0, 0
				b.ReportAllocs()
				for b.Loop() {
					data := full[i%2]
					if i%every != 0 {
						data = delta[i%2]
					}
					var f Frame
					if err := json.Unmarshal(data, &f); err != nil {
						b.Fatal(err)
					}
					if err := u.expand(&f); err != nil {
						b.Fatal(err)
					}
					if err := r.receive(s, f); err != nil {
						b.Fatal(err)
					}
					total += len(data)
					i++
				}
				b.ReportMetric(float64(total)/float64(i), "wire-B/op")
			})
		}
	}
}

func TestLaneCountsPreservePendingKeyChange(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{profileStatus: make(chan Frame, 1)}
	u := laneUpdates{enabled: true}
	base := countFrame(t, &u, `{"type":"status","runtime":{"lanes":[{"lane_id":"a"}]},"key_report":{"calibration_key_hashes":{"x":"key"},"slice_gpu_counts":{"x":2},"config_fingerprints":{"x":"hash"}}}`)
	r.enqueueStatus(s, base)
	r.enqueueStatus(s, countFrame(t, &u, `{"type":"lane_counts","counts":{"a":1}}`))
	f := <-s.profileStatus
	if f.Report.Keys["x"] != "key" || f.Report.Counts["x"] != 2 || f.Report.Fingerprints["x"] != "hash" || string(f.Runtime["lanes"]) != `[{"lane_id":"a","active_requests":1}]` {
		t.Fatal("lost calibration or occupancy while coalescing status")
	}
}

func TestSyncedCatalogBypassesBusyStore(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.Capabilities = Postgres{}
	s := &session{Snapshot: Snapshot{Provider: 1}, catalogSynced: true}
	r.sessions[1] = s
	r.syncLocks[1].Lock()
	defer r.syncLocks[1].Unlock()
	done := make(chan struct{})
	go func() { r.persistCapabilities(s); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("unchanged status blocked on catalog sync")
	}
}
