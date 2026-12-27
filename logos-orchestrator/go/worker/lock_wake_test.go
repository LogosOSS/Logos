package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func lockedSleeper(id, devices string) map[string]any {
	return map[string]any{
		"model": "org/model", "lane_id": id, "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": devices,
		"lane_config": map[string]any{"model": "org/model", "gpu_devices": devices},
	}
}

func lockWakeFixture(t *testing.T) (*Registry, *session, map[string]any, []restoreLock) {
	t.Helper()
	f := coldFixture()
	f["lanes"] = []any{lockedSleeper("ready", "1,2")}
	r, s, _ := residentRegistry(t, f)
	r.warmQueue = nil
	s.life = t.Context()
	s.pending = make(map[string]pendingCommand)
	s.writing = make(chan struct{}, 1)
	s.mergeLock("ready", lockRevision{10, true})
	return r, s, f, []restoreLock{{"ready", 10, map[string]map[string]any{}}}
}

func TestLockedSleeperRequiresWakeWithoutTraffic(t *testing.T) {
	r, s, _, locks := lockWakeFixture(t)
	now := time.Now()
	propose := func() *restoreWork { return prepareLocked(locks, s.residency.rows, nil, nil, now) }
	if p := planCold(s, "org/model"); p == nil || p.action != "wake_lane" {
		t.Fatal("fixture cannot wake")
	}
	job := propose()
	if job == nil || job.id != "ready" || job.command != "wake_lane" || !r.canRestore(s, job, &residencyAction{}) {
		t.Fatalf("missing locked wake: %+v", job)
	}
	whole := append(locks, restoreLock{"*", 11, map[string]map[string]any{}})
	if prepareLocked(whole, s.residency.rows, nil, nil, now) != nil {
		t.Fatal("worker-wide lock must preserve sleep")
	}
	if prepareLocked(locks, s.residency.rows, []LaneHold{{ModelScoped: true, Model: "org/model"}}, nil, now) != nil {
		t.Fatal("ignored durable benchmark hold")
	}
	if prepareLocked(locks, s.residency.rows, nil, map[string]time.Time{"ready": now.Add(time.Second)}, now) != nil {
		t.Fatal("ignored cooldown")
	}
	s.residency.rows[0].State, s.residency.rows[0].Sleep = "loaded", "awake"
	if propose() != nil {
		t.Fatal("woke serving lane")
	}
	s.residency.rows[0].State, s.residency.rows[0].Sleep = "sleeping", "sleeping"
	locks[0].record["ready"]["unloading"] = float64(3)
	if propose() != nil {
		t.Fatal("interfered with unloading")
	}
}

func TestLockedWakeRechecksSnapshotBeforeCommand(t *testing.T) {
	for _, reason := range []string{"worker lock", "unlock", "new revision", "busy", "queued", "booked", "transfer", "VRAM", "no profile", "no telemetry", "concurrent load", "benchmark", "live benchmark", "worker disconnect", "durable refusal"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, f, locks := lockWakeFixture(t)
				life, cancel := context.WithCancel(t.Context())
				defer cancel()
				s.life = life
				store := wantedRestore{job: prepareLocked(locks, s.residency.rows, nil, nil, time.Now()), permitted: make(chan bool, 1)}
				r.ColdGuards = store
				r.reconcileLockedLanes(s)
				synctest.Wait()
				if s.residency.action == nil {
					t.Fatal("missing reservation")
				}
				switch reason {
				case "worker lock":
					s.mergeLock("*", lockRevision{3, true})
				case "unlock":
					s.mergeLock("ready", lockRevision{11, false})
				case "new revision":
					s.mergeLock("ready", lockRevision{12, true})
				case "busy":
					s.residency.rows[0].Active = json.RawMessage("1")
				case "queued":
					s.residency.rows[0].Backend.Waiting = json.RawMessage("1")
				case "booked":
					s.warm.active["ready"] = 1
				case "transfer":
					s.Runtime["lane_transfers"] = json.RawMessage("[{}]")
				case "VRAM":
					f["devices"].(map[string]any)["devices"].([]any)[1].(map[string]any)["memory_free_mb"] = 8500
					s.Runtime = coldRuntime(t, f)
				case "no profile":
					delete(s.Runtime, "model_profiles")
				case "no telemetry":
					delete(s.Runtime, "devices")
				case "concurrent load":
					s.cold = &coldProposal{lane: "another"}
				case "live benchmark":
					s.benchmark = &BenchmarkReservation{lane: "ready", model: "another"}
				case "benchmark":
					r.SetBenchmarkJournal(3, JournalHold{Provider: 7, Model: "org/model"})
				case "worker disconnect":
					cancel()
				}
				if reason != "worker disconnect" {
					store.permitted <- reason != "durable refusal"
				}
				synctest.Wait()
				if s.residency.mutating() || len(s.pending) > 0 || len(s.restoreRetry) > 0 {
					t.Fatal("superseded wake consumed a reservation or cooldown")
				}
			})
		})
	}
}

func TestLockedWakeOnlyConfirmsServingLane(t *testing.T) {
	for _, outcome := range []string{"refused", "removed", "switched", "completed"} {
		synctest.Test(t, func(t *testing.T) {
			r, s, f, locks := lockWakeFixture(t)
			// A second locked copy needs GPU 0, which cannot fit its shard.
			// A serving peer of the same model cannot cancel the lock either.
			awake := lockedSleeper("awake", "0")
			awake["runtime_state"], awake["sleep_state"] = "loaded", "awake"
			f["lanes"] = append(f["lanes"].([]any), lockedSleeper("tight", "0,1"), awake)
			s.Runtime = coldRuntime(t, f)
			s.residency.observe(s, time.Now())
			s.warm.observe(s.Runtime)
			s.mergeLock("tight", lockRevision{11, true})
			locks = append(locks, restoreLock{"tight", 11, map[string]map[string]any{}})
			store := wantedRestore{job: prepareLocked(locks, s.residency.rows, nil, nil, time.Now()), permitted: make(chan bool, 1)}
			r.ColdGuards = store
			r.coldWakeDelay, r.coldLoadDelay = 10*time.Second, time.Hour
			s.mergeLock("ready", lockRevision{9, false})
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
			peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.CloseNow()
			defer s.conn.CloseNow()
			store.permitted <- true
			r.reconcileLockedLanes(s)
			if s.residency.action == nil {
				t.Fatal("no eligible locked lane")
			}
			var msg struct {
				ID     string `json:"cmd_id"`
				Action string
				Params map[string]any
			}
			if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != "wake_lane" || len(msg.Params) != 1 || msg.Params["lane_id"] != "ready" {
				t.Fatal(msg, err)
			}
			if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: outcome != "refused"}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if outcome == "refused" {
				if s.residency.mutating() || time.Until(s.restoreRetry["ready"]) != r.coldWakeDelay {
					t.Fatal("failed wake must release reservation and use lane wake cooldown")
				}
				return
			}
			if outcome == "removed" || outcome == "switched" {
				if outcome == "removed" {
					f["lanes"] = f["lanes"].([]any)[1:]
				} else {
					f["lanes"].([]any)[0].(map[string]any)["model"] = "other"
				}
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if s.residency.mutating() || len(s.restoreRetry) > 0 {
					t.Fatal("obsolete wake blocked a replacement")
				}
				return
			}
			for _, sleep := range []string{"sleeping", "awake"} {
				l := f["lanes"].([]any)[0].(map[string]any)
				l["runtime_state"], l["sleep_state"] = "loaded", sleep
				if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if s.residency.mutating() != (sleep == "sleeping") || len(s.restoreRetry) > 0 {
					t.Fatalf("incorrect confirmation for %s", sleep)
				}
			}
		})
	}
}

func TestLockedWakeSQLGuard(t *testing.T) {
	db := operatorDB(t)
	ctx := t.Context()
	var id int64
	if err := db.QueryRowContext(ctx, "INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id", "wake-"+randomID()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM providers WHERE id=$1", id)
	insert := func(lane string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "INSERT INTO lane_locks(provider_id,lane_id,restore_lanes) VALUES ($1,$2,'{}')", id, lane); err != nil {
			t.Fatal(err)
		}
	}
	insert("ready")
	store := Postgres{db}
	_, s, _, _ := lockWakeFixture(t)
	job, _, err := store.captureLocked(ctx, id, s.residency.rows, nil)
	if err != nil || job == nil || job.command != "wake_lane" {
		t.Fatal(job, err)
	}
	if held, err := store.restoreStillHeld(ctx, id, job); err != nil || !held {
		t.Fatal(held, err)
	}
	insert("*")
	if held, err := store.restoreStillHeld(ctx, id, job); err != nil || held {
		t.Fatal("missed worker lock", held, err)
	}
}
