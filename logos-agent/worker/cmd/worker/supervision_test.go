package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestActivityRequiresFreshObservationAndMonotoneCount(t *testing.T) {
	f := followupFixture(t, record{"id": 7, "subagent_count": 3, "progress_reported_at": "2026-01-01T00:00:00Z"})
	report := func(body string) {
		f.file(t, false, "activity.json", body)
		f.s.collectActivity(t.Context(), 7, f.row)
	}
	report(`{"subagent_count":2,"progress_percent":80,"progress_active_s":5,"progress_reported_us":100}`)
	report(`{"progress_percent":101,"progress_active_s":5,"progress_reported_us":1767225600000001}`)
	report(`{"progress_percent":65,"progress_active_s":5,"progress_reported_us":1767225600000001}`)
	report(`{"subagent_count":4}`)
	updates := f.writes["record_session_activity"]
	if len(updates) != 2 || updates[0]["reported"] != "2026-01-01T00:00:00.000001Z" || updates[0]["count"] != nil || updates[1]["count"] != 4.0 || updates[1]["reported"] != nil {
		t.Fatal(updates)
	}
	f.file(t, true, "active-origin", "")
	for _, n := range []any{json.Number("2.5"), -1, "invalid", json.Number("bad")} {
		f.s.publishActiveOrigin(7, time.Unix(100, 0), record{"active_seconds": n})
	}
	got, err := os.ReadFile(filepath.Join(f.s.w.cfg.state, "7", "active-origin"))
	if err != nil || string(got) != "97.500000" {
		t.Fatal(string(got), err)
	}
}

func TestSessionLogsReassembleUsageAcrossDockerFrames(t *testing.T) {
	f := followupFixture(t, record{"id": 9})
	var stream bytes.Buffer
	for _, chunk := range []string{"[usa", "ge] in=72 out=1\n[usage] in=3 out=2\n", "[usage] in=9\n"} {
		header := [8]byte{1}
		binary.BigEndian.PutUint32(header[4:], uint32(len(chunk)))
		stream.Write(header[:])
		stream.WriteString(chunk)
	}
	f.s.w.engine = &engine{http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1.45/containers/box/logs" || req.URL.Query().Get("follow") != "true" {
			t.Fatal(req.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(&stream)}, nil
	})}}
	if err := f.s.logs(t.Context(), 9, "box"); err != nil {
		t.Fatal(err)
	}
	rows := f.writes["update_session_usage"]
	if len(rows) != 1 || rows[0]["tokens_in"] != 72.0 || rows[0]["tokens_out"] != 2.0 || len(f.writes["add_event"]) != 1 {
		t.Fatal(f.writes)
	}
}

func TestRecoveryResumesAnExistingContainerWithoutLaunchingAnother(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  []string
	}{
		{"created", []string{"start", "running"}},
		{"running", []string{"running"}},
		{"paused", []string{"running", "paused"}},
		{"exited", []string{"running"}},
	} {
		t.Run(tc.state, func(t *testing.T) {
			a := newAdmission(t)
			s := a.manager
			s.ctx = t.Context()
			var inspections atomic.Int32
			s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/v1.45/containers/box/start":
					a.actions = append(a.actions, "start")
					return response(204, nil), nil
				case "/v1.45/containers/box/json":
					inspections.Add(1)
					return response(200, record{"State": record{"Status": tc.state}}), nil
				case "/v1.45/containers/box/logs":
					return response(204, nil), nil
				default:
					t.Errorf("unexpected Docker request %s", req.URL)
					return response(400, nil), nil
				}
			})
			// Ownership can be withdrawn between the transition and the supervisor's first poll.
			s.w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if filepath.Base(req.URL.Path) == "get_session" {
					return response(200, nil), nil
				}
				return a.store(req)
			})
			row := record{"id": 42, "status": "starting", "workspace_name": "fixture"}
			if err := s.recoverJob(t.Context(), 42, row, containerRow{ID: "box", State: tc.state}); err != nil {
				t.Fatal(err)
			}
			s.tasks.Wait()
			if !slices.Equal(a.actions, tc.want) || inspections.Load() != 1 || len(s.jobs) != 0 {
				t.Fatal(a.actions, inspections.Load(), s.jobs)
			}
		})
	}
}

func TestVanishedPausedContainerReleasesItsReservation(t *testing.T) {
	a := newAdmission(t)
	s := a.manager
	s.ctx = t.Context()
	row := record{"id": 42, "status": "paused", "container_id": "box", "no_push": true, "memory_mb": 512}
	a.sessions = []record{row}
	s.w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1.45/containers/json" {
			t.Errorf("unexpected Docker request %s", req.URL)
			return response(400, nil), nil
		}
		return response(200, []record{}), nil
	})
	// A clean result racing a pause cannot claim the finalizer.
	if err := s.recordOutcome(t.Context(), 42, 0, ""); err != nil || row["status"] != "paused" || len(a.actions) != 0 {
		t.Fatal(err, row, a.actions)
	}
	if ok, err := s.resume(t.Context(), row, "test"); err != nil || ok {
		t.Fatal(err, ok)
	}
	s.tasks.Wait()
	if row["status"] != "failed" || s.held() != 0 || !slices.Equal(a.actions, []string{"failed"}) {
		t.Fatal(row, a.actions, s.held())
	}
}
