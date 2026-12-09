package worker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestBenchmarkBookingDrainsBeforeMeasurementAndRejectsLateRelease(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 17, ID: "first", Heartbeat: time.Now(), HasStatus: true}}
	s.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"a","model":"m","runtime_state":"loaded"},{"lane_id":"b","model":"m","runtime_state":"loaded"},{"lane_id":"c","model":"other","runtime_state":"loaded"}]`)})
	r.sessions[17] = s
	booking, e := r.AcquireWarm(t.Context(), []int64{17}, "m", 1)
	if e != nil {
		t.Fatal(e)
	}
	parent, e := r.ReserveBenchmark(17, "first", "m", -5, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = parent.Pin("b"); e != nil {
		t.Fatal(e)
	}
	job, e := r.ReserveBenchmark(17, "first", "m", 99, parent)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := r.ReserveBenchmark(17, "first", "other", 100, nil); !errors.Is(e, ErrBenchmarkBusy) {
		t.Fatal(e)
	}
	short, cancel := context.WithTimeout(t.Context(), time.Millisecond*10)
	defer cancel()
	if e := job.WaitDrained(short); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("unreleased request: %v", e)
	}
	booking.Release()
	if e := job.WaitDrained(t.Context()); e != nil {
		t.Fatal(e)
	}
	other, e := r.AcquireWarm(t.Context(), []int64{17}, "other", 1)
	if e != nil {
		t.Fatal(e)
	}
	other.Release()
	expired, stop := context.WithTimeout(t.Context(), time.Millisecond*10)
	defer stop()
	if _, e := r.AcquireWarm(expired, []int64{17}, "m", 1); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	measured, e := r.AcquireWarm(job.Context(t.Context()), []int64{17}, "m", 1)
	if e != nil || measured.Lane != "b" {
		t.Fatal(measured, e)
	}
	measured.Release()
	r.enqueueWarm("m", &warmWaiter{ctx: t.Context(), providers: []int64{17}})
	retry, e := measured.Recheck(job.Context(t.Context()), "m", 1)
	if e != nil || retry.Lane != "b" {
		t.Fatal("unprivileged queue blocked owned retry", e)
	}
	retry.Release()
	delete(r.warmQueue, "m")
	job.Release()
	if job.Current() || !parent.Current() {
		t.Fatal("child did not return authority to parent")
	}
	second, e := r.ReserveBenchmark(17, "first", "m", 100, parent)
	if e != nil {
		t.Fatal(e)
	}
	job.Release()
	if !second.Current() {
		t.Fatal("old job released its successor")
	}
	parent.Release()
	if second.Current() {
		t.Fatal("released parent retained an active child")
	}
	replacement := &session{Snapshot: s.Snapshot}
	replacement.ID = "second"
	replacement.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"b","model":"m","runtime_state":"loaded"}]`)})
	r.sessions[17] = replacement
	expired, stop = context.WithTimeout(t.Context(), time.Millisecond*10)
	defer stop()
	if _, e := r.AcquireWarm(job.Context(expired), []int64{17}, "m", 1); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal("expired benchmark access on new connection", e)
	}
}

func TestTemporaryBenchmarkAndProductionShareColdLoadSlot(t *testing.T) {
	r := NewRegistry(time.Minute)
	s := &session{Snapshot: Snapshot{Provider: 17, ID: "local", Heartbeat: time.Now(), HasStatus: true}}
	r.sessions[17] = s
	hold, e := r.ReserveBenchmark(17, "local", "demo", -5, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer hold.Release()
	if e = hold.Pin("temporary"); e != nil {
		t.Fatal(e)
	}
	s.cold = &coldProposal{model: "production"}
	if _, e = hold.HoldTemporaryLoad(); !errors.Is(e, ErrBenchmarkBusy) {
		t.Fatal(e)
	}
	s.cold = nil
	end, e := hold.HoldTemporaryLoad()
	if e != nil {
		t.Fatal(e)
	}
	if s.cold.model != "demo" || s.cold.lane != "temporary" {
		t.Fatal(s.cold)
	}
	end()
	if s.cold != nil {
		t.Fatal("cold-load slot retained after lane readiness")
	}
	s.cold = &coldProposal{model: "production"}
	end()
	if s.cold == nil {
		t.Fatal("late cleanup released another load")
	}
}
