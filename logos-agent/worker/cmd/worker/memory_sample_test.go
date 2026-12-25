package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path"
	"testing"
	"time"
)

// Incomplete sessions must never publish a partial total as live usage or as a peak.
func TestSessionMemorySamplesAndExpiry(t *testing.T) {
	manager := newAdmission(t).manager
	w := manager.w
	w.sessions = manager
	row := func(session, name, state string) containerRow {
		return containerRow{ID: name, State: state, Labels: map[string]string{
			ownerLabel: w.engine.owner, "logos.agent.managed": "true", "logos.agent.session": session,
		}}
	}
	containers := []containerRow{
		row("1", "agent", "paused"), row("1", "verify", "running"),
		row("2", "preparation", "running"), row("2", "gone", "running"), row("3", "old", "exited"),
		row("4", "negative", "running"), row("5", "limit", "running"), row("6", "zero", "running"), row("7", "missing", "running"),
	}
	readings := map[string]record{
		"agent": {"usage": 100}, "verify": {"usage": 200}, "preparation": {"usage": 300},
		"negative": {"usage": -1}, "limit": {"limit": 4096}, "zero": {"usage": 0}, "missing": {},
	}
	w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1.45/containers/json" {
			if req.URL.Query().Get("all") != "false" {
				t.Error("expected live containers only")
			}
			return response(200, containers), nil
		}
		q := req.URL.Query()
		if req.Method != "GET" || path.Base(req.URL.Path) != "stats" || q.Get("stream") != "false" || q.Get("one-shot") != "true" {
			t.Error("expected one-shot Docker stats")
		}
		name := path.Base(path.Dir(req.URL.Path))
		if name == "gone" {
			return response(404, nil), nil
		}
		stats, ok := readings[name]
		if !ok {
			t.Errorf("unexpected container %q", name)
		}
		return response(200, record{"memory_stats": stats}), nil
	})
	want := map[int64]int64{1: 300, 6: 0}
	var peaks int
	var live map[int64]int64
	w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Samples   map[int64]int64 `json:"samples"`
			Resources struct {
				Memory map[int64]int64 `json:"memory"`
			} `json:"resources"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		switch path.Base(req.URL.Path) {
		case "record_memory_peaks":
			peaks++
			if !maps.Equal(body.Samples, want) {
				t.Errorf("wrong peaks: %v", body.Samples)
			}
			return response(200, nil), nil
		case "heartbeat":
			live = body.Resources.Memory
			return response(200, record{"last_contact": "ok"}), nil
		default:
			return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
		}
	})
	check := func(expected map[int64]int64) {
		t.Helper()
		live = nil
		if _, err := w.report(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		if live == nil || !maps.Equal(live, expected) {
			t.Fatalf("live memory %v, want %v", live, expected)
		}
	}
	if err := w.sampleMemory(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(want)
	w.memoryStamp = time.Now().Add(-10 * time.Second)
	check(nil)
	containers = nil
	if err := w.sampleMemory(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(nil)
	if peaks != 1 {
		t.Fatalf("wrote %d peak reports, want 1", peaks)
	}
}
