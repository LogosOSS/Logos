package worker

import (
	"errors"
	"testing"
	"time"
)

func TestPersistedNightlyJournalFencesReconnectedWorker(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.RestoreBenchmarkJournals(map[int64]JournalHold{3: {Provider: 19, Model: "demo", Lane: "a"}})
	s := &session{Snapshot: Snapshot{Provider: 19, ID: "fresh", Heartbeat: time.Now(), HasStatus: true}}
	r.sessions[19] = s
	if r.benchmarkAllows(s, "demo", "a", nil) || !r.benchmarkAllows(s, "other", "b", nil) {
		t.Fatal("model-scoped hold")
	}
	if _, e := r.ReserveBenchmark(19, s.ID, "demo", 88, nil); !errors.Is(e, ErrBenchmarkBusy) {
		t.Fatal(e)
	}
	h, e := r.ReserveBenchmark(19, s.ID, "demo", -3, nil)
	if e != nil {
		t.Fatal(e)
	}
	child, e := r.ReserveBenchmark(19, s.ID, "demo", 100, h)
	if e != nil || !r.benchmarkAllows(s, "demo", "a", child) {
		t.Fatal(e)
	}
	if r.BenchmarkTrial(19, "demo") != 100 || r.BenchmarkTrial(19, "other") != 0 {
		t.Fatal("active trial belongs to another model")
	}
	child.Release()
	h.Release()
	if r.benchmarkAllows(s, "demo", "a", nil) {
		t.Fatal("losing a socket handle cleared a journal")
	}
	r.SetBenchmarkJournal(3, JournalHold{Provider: 19, Model: "*"})
	if r.benchmarkAllows(s, "other", "b", nil) {
		t.Fatal("legacy recovery holds whole worker")
	}
	r.SetBenchmarkJournal(3, JournalHold{})
	if !r.benchmarkAllows(s, "demo", "a", nil) {
		t.Fatal("journal remained after durable release")
	}
}
