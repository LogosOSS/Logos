package worker

import (
	"context"
	"github.com/prometheus/client_golang/prometheus"
	"testing"
	"testing/synctest"
)

func TestBacklogReasonDistinguishesSpentReportBudget(t *testing.T) {
	r := peerFixture(t, "simple")
	s := r.sessions[1]
	lane := &s.warm.lanes[0]
	lane.waiting = 1
	check := func(want string) {
		t.Helper()
		admission := r.debugModel(s, nil, "m", ownership{}, false)["admission"].(map[string]any)
		if admission["reason"] != want || admission["can_admit"] != false || admission["batch_limit"] != 0 {
			t.Errorf("expected %s, got %v", want, admission)
		}
	}
	check("backend_queue")
	s.warm.lanes = append(s.warm.lanes, warmLane{id: "clear", model: "m", step: 1, parallel: 1})
	s.warm.fresh["clear"] = 1
	check("awaiting_signal")
}

func TestQueuedAdmissionReportsEngineAndBudgetHolds(t *testing.T) {
	for _, reason := range []string{"backend_queue", "awaiting_signal", "worker_capacity"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := prometheus.NewRegistry()
				r := peerFixture(t, "simple")
				r.RegisterSchedulerMetrics(reg)
				s := r.sessions[1]
				lane := s.warm.lanes[0]
				switch reason {
				case "backend_queue":
					s.warm.lanes[0].waiting = 1
				case "awaiting_signal":
					s.warm.fresh[lane.id] = lane.step
				case "worker_capacity":
					s.bookedModels = map[string]int{"m": bookingLimit(s.warm.liveLanes["m"])}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() { _, _ = r.AcquireWarm(ctx, []int64{1}, "m", 1) }()
				synctest.Wait()
				cancel()
				synctest.Wait()
				families, err := reg.Gather()
				if err != nil {
					t.Fatal(err)
				}
				for _, family := range families {
					if family.GetName() == "logos_admission_holds_total" {
						samples := family.Metric
						if len(samples) != 1 || samples[0].GetCounter().GetValue() != 1 || len(samples[0].Label) != 1 || samples[0].Label[0].GetValue() != reason {
							t.Fatalf("want one %s hold, got %v", reason, samples)
						}
						return
					}
				}
				t.Fatal("missing admission hold metric")
			})
		})
	}
}
