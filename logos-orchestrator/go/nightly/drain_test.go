package nightly

import "testing"

func TestIdleNeedsReliableWorkerCounts(t *testing.T) {
	for _, key := range []string{"requests_running", "queue_waiting"} {
		for _, count := range []any{1, "2", " 3 ", true, "unknown", []any{1}} {
			if idle(data{"active_requests": 0, "backend_metrics": data{key: count}}) {
				t.Errorf("reported idle despite %s=%#v", key, count)
			}
		}
		for _, count := range []any{nil, 0, "0", "0.0"} {
			if !idle(data{"active_requests": 0, "backend_metrics": data{key: count}}) {
				t.Errorf("zero %s=%#v not accepted", key, count)
			}
		}
	}
	for _, lane := range []data{nil, {}, {"active_requests": 1}, {"active_requests": "0"}, {"active_requests": 0, "backend_metrics": "unknown"}} {
		if idle(lane) {
			t.Errorf("reported idle with missing or inconsistent counters: %v", lane)
		}
	}
}

func TestRecoveryDrainsModelReplicasAndJournalLanesOnly(t *testing.T) {
	journal := data{"lane_id": "warm", "model": "demo", "slept_lanes": []any{data{"lane_id": "sleeping"}}, "removed_lanes": []any{data{"lane_id": "removed"}}}
	active := data{"model": "other", "lane_id": "unrelated", "active_requests": 1}
	r := data{"lanes": []any{active}}
	if !idleForRecovery(journal, r) || idleForRecovery(data{}, r) {
		t.Fatal("unrelated traffic should block only a worker-wide recovery")
	}
	active["model"] = "demo"
	if idleForRecovery(journal, r) {
		t.Fatal("ignored a busy replica")
	}
	active["model"] = "other"
	for _, id := range []string{"warm", "sleeping", "removed"} {
		active["lane_id"] = id
		if idleForRecovery(journal, r) {
			t.Errorf("ignored active lane %q", id)
		}
	}
	active["active_requests"] = 0
	if !idleForRecovery(journal, r) {
		t.Fatal("blocked a drained worker")
	}
	if idleForRecovery(journal, data{}) || idleForRecovery(journal, data{"lanes": []any{}, "node_health": data{"healthy": false}}) {
		t.Fatal("missing or unhealthy runtime considered idle")
	}
}
