package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func maintenanceFixture() (*Registry, *time.Time) {
	r := NewRegistry(time.Minute)
	now := time.Now()
	r.maintenance = newMaintenanceLeases()
	r.maintenance.now = func() time.Time { return now }
	r.maintenance.ttl = 10 * time.Second
	r.maintenance.maximum = time.Minute
	r.maintenance.settle = 4 * time.Second
	r.maintenance.hourly = 2
	for _, id := range []int64{1, 2} {
		s := &session{Snapshot: Snapshot{Provider: id, Worker: "gpu-" + strconv.FormatInt(id, 10), ID: "session", Capabilities: []string{"shared", "model-" + strconv.FormatInt(id, 10)}, HasStatus: true, Heartbeat: now, Runtime: map[string]json.RawMessage{}}}
		r.sessions[id] = s
	}
	return r, &now
}
func TestMaintenanceOwnershipAndDrain(t *testing.T) {
	r, now := maintenanceFixture()
	call := func(id int64, tag, op, busy string) map[string]any {
		_, x := r.maintenanceOp(id, tag, op, busy)
		return x
	}
	for _, reason := range []string{"benchmark_reserved", "calibration_claimed", "maintenance_state_unknown"} {
		if x := call(1, "a", "cordon", reason); x["reason"] != reason {
			t.Fatal(x)
		}
	}
	r.sessions[1].calibrating = true
	if x := call(1, "a", "cordon", ""); x["reason"] != "calibrating" {
		t.Fatal(x)
	}
	r.sessions[1].calibrating = false
	x := call(1, "a", "cordon", "")
	if x["drained"] != false || !slices.Equal(x["sole_replica_models"].([]string), []string{"model-1"}) || !r.IsCordoned(1) {
		t.Fatal(x)
	}
	if x := call(1, "b", "cordon", ""); x["reason"] != "held_by_other_deployment" {
		t.Fatal(x)
	}
	if x := call(2, "a", "cordon", ""); x["holder"] != "gpu-1" {
		t.Fatal(x)
	}
	if x := call(2, "a", "release", ""); x["status"] != "no_lease" {
		t.Fatal(x)
	}
	r.sessions[1].Runtime["lanes"] = json.RawMessage(`[{"active_requests":1,"backend_metrics":{"requests_running":"2","queue_waiting":1}}]`)
	r.sessions[1].warm.active = map[string]int{"a": 2}
	*now = now.Add(5 * time.Second)
	x = call(1, "a", "status", "")
	if x["drained"] != false || x["in_flight"].(map[string]int)["worker"] != 3 || x["in_flight"].(map[string]int)["orchestrator"] != 2 {
		t.Fatal(x)
	}
	r.sessions[1].Runtime = nil
	r.sessions[1].warm.active = nil
	call(1, "a", "status", "")
	*now = now.Add(4 * time.Second)
	if x := call(1, "a", "status", ""); x["drained"] != true {
		t.Fatal(x)
	}
	r.sessions[1].Heartbeat = time.Now().Add(-time.Hour)
	if x := call(1, "a", "status", ""); x["online"] != false || x["drained"] != true {
		t.Fatal(x)
	}
	delete(r.sessions, 1)
	if x := call(1, "a", "status", ""); x["session_id"] != nil || x["drained"] != true {
		t.Fatal(x)
	}
	if x := call(1, "b", "release", ""); x["status"] != "held_by_other_deployment" {
		t.Fatal(x)
	}
	if x := call(1, "a", "release", ""); x["status"] != "released" || r.IsCordoned(1) {
		t.Fatal(x)
	}
	if _, ok := r.acceptDeploymentReport(1, "unheld"); ok {
		t.Fatal("unknown deployment admitted")
	}
	if _, ok := r.acceptDeploymentReport(1, "a"); !ok {
		t.Fatal("report dropped")
	}
	if _, ok := r.acceptDeploymentReport(1, "a"); ok {
		t.Fatal("budget exceeded")
	}
	*now = now.Add(time.Hour)
	if _, ok := r.acceptDeploymentReport(1, "a"); !ok {
		t.Fatal("budget did not recover")
	}
}
func TestMaintenanceBoundedHistoryAndRevocation(t *testing.T) {
	r, now := maintenanceFixture()
	r.maintenanceOp(1, "a", "cordon", "")
	*now = now.Add(10 * time.Second)
	if !r.IsCordoned(1) {
		t.Fatal("expiry at TTL boundary")
	}
	*now = now.Add(time.Nanosecond)
	if r.IsCordoned(1) {
		t.Fatal("inactivity lease still held")
	}
	r.maintenanceOp(1, "a", "cordon", "")
	if c, _ := r.maintenanceOp(1, "old", "admin-release", ""); c != 409 {
		t.Fatal(c)
	}
	if c, _ := r.maintenanceOp(1, "a", "admin-release", ""); c != 200 {
		t.Fatal(c)
	}
	if _, x := r.maintenanceOp(1, "a", "cordon", ""); x["reason"] != "lease_revoked" {
		t.Fatal(x)
	}
	r.maintenanceOp(1, "b", "cordon", "")
	for range 7 {
		*now = now.Add(9 * time.Second)
		r.maintenanceOp(1, "b", "status", "")
	}
	if _, x := r.maintenanceOp(1, "b", "cordon", ""); x["reason"] != "lease_duration_exceeded" {
		t.Fatal(x)
	}
	for i := range 4096 {
		r.maintenance.history[1][strconv.Itoa(i)] = &rememberedDeployment{start: *now}
	}
	if _, x := r.maintenanceOp(1, "new", "cordon", ""); x["reason"] != "deployment_history_full" {
		t.Fatal(x)
	}
}

type maintenanceIdentity struct {
	repository
	busy string
	err  error
}

func (m maintenanceIdentity) NodeBusy(context.Context, int64) (string, error) { return m.busy, m.err }
func (m maintenanceIdentity) MaintenanceHolders(context.Context) (map[string][]map[string]any, error) {
	return map[string][]map[string]any{"calibrations": {}, "benchmarks": {}, "recoveries": {}}, m.err
}
func TestMaintenanceHTTPAndDeduplicatedReports(t *testing.T) {
	r, _ := maintenanceFixture()
	api := API{Registry: r, Identities: maintenanceIdentity{}, AllowInsecure: true}
	mux := http.NewServeMux()
	api.Routes(mux)
	call := func(method, path, body, secret string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %d: %s", path, w.Code, w.Body)
		}
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	p := nodePath + "node-maintenance/"
	body := `{"shared_key":"worker-key","deployment_id":"d1"}`
	op := func(action string, want int) map[string]any { return call("POST", p+action, body, "", want) }
	api.AllowInsecure = false
	op("cordon", 400)
	api.AllowInsecure = true
	call("POST", p+"cordon", `{"shared_key":"unknown","deployment_id":"d1"}`, "", 404)
	call("POST", p+"cordon", `{"shared_key":"worker-key","deployment_id":"bad\nname"}`, "", 422)
	api.Identities = maintenanceIdentity{err: sql.ErrConnDone}
	if x := op("cordon", 200); x["reason"] != "maintenance_state_unknown" {
		t.Fatal(x)
	}
	api.Identities = maintenanceIdentity{}
	op("cordon", 200)
	op("status", 200)
	t.Setenv("LOGOS_INTERNAL_SECRET", "secret")
	call("GET", "/internal/maintenance/status", "", "bad", 401)
	rows := call("GET", "/internal/maintenance/status", "", "secret", 200)
	if len(rows["node_maintenance"].([]any)) != 1 {
		t.Fatal(rows)
	}
	call("POST", p+"admin/status", `{"logos_key":"ordinary"}`, "", 403)
	call("POST", p+"admin/status", `{"logos_key":"administrator"}`, "", 200)
	deliveries := 0
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Header.Get("Authorization") != "Bearer secret" || q.Header.Get("Idempotency-Key") != "deployment:3:d1" {
			t.Error("wrong notification scope")
		}
		var n map[string]any
		json.NewDecoder(q.Body).Decode(&n)
		if n["type"] != "deployment_failed" || n["title"] != "Deploying 1.0 on provider 3 failed" || n["body"] != "First sentence.\nrun 123" {
			t.Errorf("%v", n)
		}
		deliveries++
		if deliveries == 1 {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(201)
		}
	}))
	defer endpoint.Close()
	t.Setenv("LOGOS_WEBSERVICE_URL", endpoint.URL)
	report := `{"shared_key":"worker-key","deployment_id":"d1","tag":"1.0","outcome":"failed","message":"First sentence. Additional details.","requested_by":"https://example.test/runs/123"}`
	call("POST", p+"report", report, "", 503)
	call("POST", p+"report", report, "", 200)
	if x := call("POST", p+"report", report, "", 200); x["status"] != "dropped" {
		t.Fatal(x)
	}
	call("POST", "/internal/maintenance/node/release", `{"provider_id":3,"deployment_id":"other"}`, "secret", 409)
	call("POST", p+"admin/release", `{"logos_key":"administrator","provider_id":3,"deployment_id":"d1"}`, "", 200)
	if x := op("cordon", 200); x["reason"] != "lease_revoked" {
		t.Fatal(x)
	}
	call("POST", "/internal/maintenance/node/release", `{"provider_id":3,"deployment_id":"d1"}`, "secret", 404)
}
func TestMaintenanceSimultaneousGrants(t *testing.T) {
	r, _ := maintenanceFixture()
	var granted atomic.Int64
	var wg sync.WaitGroup
	for _, id := range []int64{1, 2} {
		wg.Go(func() {
			_, x := r.maintenanceOp(id, "a", "cordon", "")
			if x["status"] == "granted" {
				granted.Add(1)
			}
		})
	}
	wg.Wait()
	if granted.Load() != 1 {
		t.Fatal("concurrent grants", granted.Load())
	}
}
func TestMaintenanceWarmLeaseIsCountedUntilRelease(t *testing.T) {
	r, _ := maintenanceFixture()
	s := r.sessions[1]
	s.Capabilities = []string{"model-a"}
	s.warm.observe(map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"a","model":"model-a","runtime_state":"loaded","context_length":4096}]`)})
	lease, e := r.AcquireWarm(t.Context(), []int64{1}, "model-a", 1)
	if e != nil {
		t.Fatal(e)
	}
	_, x := r.maintenanceOp(1, "deploy", "cordon", "")
	if x["in_flight"].(map[string]int)["orchestrator"] != 1 {
		t.Fatal(x)
	}
	lease.Release()
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer stop()
	if _, e = r.AcquireWarm(ctx, []int64{1}, "model-a", 1); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("cordoned warm worker still bookable: %v", e)
	}
	r.maintenanceOp(1, "deploy", "release", "")
	if lease, e = r.AcquireWarm(t.Context(), []int64{1}, "model-a", 1); e != nil {
		t.Fatal(e)
	}
	lease.Release()
}
