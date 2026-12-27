package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func lifecycleWorker(t *testing.T) *admissionFixture {
	t.Helper()
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "")
	t.Setenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN", "")
	t.Setenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET", "")
	a := newAdmission(t)
	w := a.manager.w
	w.sessions = a.manager
	w.cfg.identity = t.TempDir()
	w.cfg.workspace = "fixture"
	w.cfg.egressNet = "helper"
	w.cfg.artVolume = "artifacts"
	w.cfg.scheduler = 2 * time.Second
	w.cfg.hostShare = .5
	return a
}

func TestWorkerCannotStartWithoutHostBudgetAndRegistration(t *testing.T) {
	for _, failure := range []string{"budget", "unregistered"} {
		t.Run(failure, func(t *testing.T) {
			a := lifecycleWorker(t)
			w := a.manager.w
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			w.engine.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1.45/info" {
					t.Error("engine accessed before registration", req.URL.Path)
				}
				if failure == "budget" {
					return response(200, record{}), nil
				}
				return response(200, record{"ID": "fixture", "MemTotal": 1024 << 20}), nil
			})
			registrations := 0
			w.core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				registrations++
				var data record
				if err := json.NewDecoder(req.Body).Decode(&data); err != nil || filepath.Base(req.URL.Path) != "heartbeat" || data["ready"] != false {
					t.Error(err, req.URL, data)
				}
				stop()
				return response(503, nil), nil
			})
			health := filepath.Join(t.TempDir(), "health")
			err := w.serve(ctx, health)
			if failure == "budget" && (err == nil || !strings.Contains(err.Error(), "memory budget") || registrations != 0) {
				t.Fatal(err, registrations)
			}
			if failure == "unregistered" && (!errors.Is(err, context.Canceled) || registrations != 1) {
				t.Fatal(err, registrations)
			}
			if _, err := os.Stat(health); !os.IsNotExist(err) || w.ready.Load() || w.sessions.ctx != nil {
				t.Fatal("worker started before successful registration")
			}
		})
	}
}

const commandID = "00000000-0000-4000-8000-000000000042"

type lifecycleFixture struct {
	*admissionFixture
	t                          *testing.T
	stop                       context.CancelFunc
	health                     string
	beats                      []bool
	imageChecks                int
	registered, reply, closing atomic.Bool
}

func (f *lifecycleFixture) engine(req *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(req.URL.Path, "/v1.45/")
	if path == "info" {
		return response(200, record{"ID": "fixture", "MemTotal": 1024 << 20}), nil
	}
	if !f.registered.Load() {
		f.t.Error("access before registration", path)
	}
	switch path {
	case "volumes/logos_agent_worker_engine_owner":
		return response(200, record{"Labels": record{ownerLabel: "owner"}}), nil
	case "volumes/artifacts", "_ping":
		return response(200, record{}), nil
	case "networks/local", "networks/helper":
		return response(200, record{"Internal": path == "networks/local"}), nil
	case "images/fixture/json":
		f.imageChecks++
		if f.imageChecks == 1 {
			return response(404, nil), nil
		}
		return response(200, record{}), nil
	case "containers/json":
		if req.URL.Query().Get("all") == "true" && !f.closing.Load() {
			return response(200, []record{}), nil
		}
	case "containers/box/stats":
		return response(200, record{"memory_stats": record{"usage": 17}}), nil
	}
	return f.docker(req)
}

func (f *lifecycleFixture) heartbeat(req *http.Request) (*http.Response, error) {
	var body struct {
		Ready     bool
		Resources record
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	f.beats = append(f.beats, body.Ready)
	result := record{"last_contact": "ok"}
	switch len(f.beats) {
	case 1:
		return response(503, nil), nil
	case 2:
		f.registered.Store(true)
	case 4:
		r := body.Resources
		if r["budget_mb"] != 512.0 || r["host_mb"] != 1024.0 || r["held_mb"] != 64.0 || r["memory"].(map[string]any)["42"] != 17.0 {
			f.t.Error("resources", r)
		}
		result["commands"] = []record{{"id": commandID, "operation": "messages", "arguments": record{"session_id": 42}}}
	case 5:
		if !f.reply.Load() {
			f.t.Error("command was not acknowledged")
		}
		return nil, io.ErrUnexpectedEOF
	case 6:
		if _, err := os.Stat(f.health); err != nil {
			f.t.Error("missing readiness file after interrupted connection", err)
		}
	case 7:
		f.stop()
	case 8:
		f.closing.Store(true)
		return response(503, nil), nil
	default:
		if len(f.beats) > 8 {
			return nil, fmt.Errorf("extra heartbeat")
		}
	}
	return response(200, result), nil
}

func (f *lifecycleFixture) core(req *http.Request) (*http.Response, error) {
	op := filepath.Base(req.URL.Path)
	if op == "heartbeat" {
		return f.heartbeat(req)
	}
	if !f.registered.Load() {
		f.t.Error("operation before registration", op)
	}
	switch op {
	case commandID:
		data, err := io.ReadAll(req.Body)
		if err != nil || !strings.HasSuffix(req.URL.Path, "/replies/"+commandID) || req.URL.Query().Get("code") != "200" || string(data) != "[]" {
			f.t.Error(req.URL, string(data), err)
		}
		if _, err := os.Stat(f.health); err != nil {
			f.t.Error("command before readiness", err)
		}
		f.reply.Store(true)
		return response(200, nil), nil
	case "get_session":
		if f.closing.Load() {
			return response(200, record{"id": 42, "status": "running", "no_push": true, "container_id": "box"}), nil
		}
	case "sessions_awaiting_checks", "sessions_owing_a_replacement", "sessions_owing_a_reply", "disposable_workspaces", "pending":
		return response(200, []record{}), nil
	case "record_memory_peaks":
		return response(200, nil), nil
	}
	return f.store(req)
}

func TestWorkerRegistersReconnectsAndDrainsDuringOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		f := &lifecycleFixture{admissionFixture: lifecycleWorker(t), t: t, stop: stop, health: filepath.Join(t.TempDir(), "health")}
		w := f.manager.w
		f.containerState = "running"
		dir := filepath.Join(w.cfg.artifacts, "42")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "messages.json"), []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
		release := w.sessions.holdMemory(64)
		defer release()
		w.core.http.Transport = roundTrip(f.core)
		w.engine.http.Transport = roundTrip(f.engine)
		if err := w.serve(ctx, f.health); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(f.beats, []bool{false, false, false, true, true, true, true, false}) || !f.reply.Load() || !f.closing.Load() {
			t.Fatal(f.beats)
		}
		if _, err := os.Stat(f.health); !os.IsNotExist(err) || w.ready.Load() || w.sessions.ctx.Err() == nil {
			t.Fatal("worker still ready after shutdown")
		}
		if !slices.Equal(f.actions, []string{"containers/box/pause", "networks/local/disconnect", "cancel", "paused"}) {
			t.Fatal("session not drained", f.actions)
		}
	})
}
