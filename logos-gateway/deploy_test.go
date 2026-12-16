package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHeldRequestsWaitForTheReleaseOrAreRefused(t *testing.T) {
	g := &Gateway{admission: newAdmission(nil, "")}
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return w
	}
	g.deploy.wait = 20 * time.Millisecond
	g.deploy.hold(time.Minute)
	refused := request()
	if refused.Code != 503 || refused.Header().Get("Retry-After") != "60" || !strings.Contains(refused.Body.String(), "not charged") {
		t.Fatalf("held too long: %d %q %s", refused.Code, refused.Header().Get("Retry-After"), refused.Body)
	}
	health := httptest.NewRecorder()
	g.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/health", nil))
	if health.Code != 200 {
		t.Fatalf("a hold must not make the instance unhealthy: %d", health.Code)
	}

	g.deploy.wait = time.Minute
	answered := make(chan int, 1)
	go func() { answered <- request().Code }()
	select {
	case code := <-answered:
		t.Fatalf("not held: %d", code)
	case <-time.After(50 * time.Millisecond):
	}
	g.deploy.open(nil)
	select {
	case code := <-answered:
		// The released request goes on to the key check, and it carries no key.
		if code != 401 {
			t.Fatalf("after the release: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still held after the release")
	}
}

func TestHoldEndsByItself(t *testing.T) {
	var d deployControl
	d.hold(10 * time.Millisecond)
	if !d.waitForRelease(t.Context(), 5*time.Second) || d.holding() != nil {
		t.Fatal("the hold did not end")
	}
}

func TestDeploymentControlAnswersTheLoopbackOnly(t *testing.T) {
	g := &Gateway{}
	call := func(method, path, from string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, nil)
		r.RemoteAddr = from
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		var status map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &status)
		return w.Code, status
	}
	health := func() int {
		code, _ := call(http.MethodGet, "/health", "127.0.0.1:1")
		return code
	}
	if code, _ := call(http.MethodPost, "/internal/deploy/retire", "10.0.0.7:4000"); code != 404 || health() != 200 {
		t.Fatalf("a neighbour changed the instance: %d", code)
	}
	if code, _ := call(http.MethodGet, "/internal/deploy/retire", "127.0.0.1:1"); code != 405 {
		t.Fatalf("GET retire: %d", code)
	}
	if code, status := call(http.MethodPost, "/internal/deploy/retire", "127.0.0.1:1"); code != 200 || status["retired"] != true || health() != 503 {
		t.Fatalf("retire: %d %v", code, status)
	}
	if code, status := call(http.MethodPost, "/internal/deploy/resume", "[::1]:1"); code != 200 || status["retired"] != false || health() != 200 {
		t.Fatalf("resume: %d %v", code, status)
	}
	if code, status := call(http.MethodPost, "/internal/deploy/hold?seconds=30", "127.0.0.1:1"); code != 200 || status["held"] != true {
		t.Fatalf("hold: %d %v", code, status)
	}
	if code, _ := call(http.MethodPost, "/internal/deploy/hold?seconds=0", "127.0.0.1:1"); code != 400 {
		t.Fatalf("a hold without an end was taken: %d", code)
	}
}

func TestOnlyRequestsFromBeforeTheMarkAreWaitedFor(t *testing.T) {
	var d deployControl
	before := d.arrived()
	d.markNow()
	time.Sleep(2 * time.Millisecond)
	after := d.arrived()
	if waiting, inFlight := d.requests(); waiting != 1 || inFlight != 2 {
		t.Fatalf("waiting %d of %d", waiting, inFlight)
	}
	before()
	if waiting, inFlight := d.requests(); waiting != 0 || inFlight != 1 {
		t.Fatalf("waiting %d of %d", waiting, inFlight)
	}
	after()
}

func TestStaleSpendListStillServesProvidersWithoutALimit(t *testing.T) {
	a := newAdmission(nil, "")
	past := time.Now().Add(-time.Minute)
	a.caps.active.Store(&providerLease{expires: past, providers: map[int]bool{1: true}})
	a.caps.blocked.Store(&providerLease{expires: past})
	if f := a.checkProviderCap(t.Context(), 2); f != nil {
		t.Fatalf("provider without a limit: %v", f)
	}
	if f := a.checkProviderCap(t.Context(), 1); f == nil || f.status != 503 {
		t.Fatalf("provider with a limit: %v", f)
	}
}

func TestLimitsThatCannotBeCheckedDoNotRejectTheRequest(t *testing.T) {
	// The stub fails every budget query, and nothing listens at the address of the rate limiter.
	db := sql.OpenDB(&priceStub{})
	t.Cleanup(func() { db.Close() })
	a := newAdmission(db, "127.0.0.1:1")
	a.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
	k := gatewayKey{id: 501, team: 551}
	if _, f := a.check(t.Context(), k, admissionPolicy{kind: "developer", rpm: 1}, deployment{provider: 502}, 10); f != nil {
		t.Fatalf("rejected: %v", f)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, f := a.check(gone, k, admissionPolicy{kind: "developer"}, deployment{provider: 502}, 10); f == nil {
		t.Fatal("a caller that is gone was let through")
	}
}

// flakyExec fails the first writes, like a database that is being replaced.
type flakyExec struct {
	calls atomic.Int32
	fail  int32
}

func (f *flakyExec) Connect(context.Context) (driver.Conn, error) { return f, nil }
func (f *flakyExec) Driver() driver.Driver                        { return nil }
func (f *flakyExec) Close() error                                 { return nil }
func (f *flakyExec) Begin() (driver.Tx, error)                    { return nil, errors.New("unexpected transaction") }
func (f *flakyExec) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (f *flakyExec) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	if f.calls.Add(1) <= f.fail {
		return nil, errors.New("connection refused")
	}
	return driver.RowsAffected(1), nil
}

func TestJobAnswerIsSavedOnceTheDatabaseAnswersAgain(t *testing.T) {
	stub := &flakyExec{fail: 1}
	db := sql.OpenDB(stub)
	t.Cleanup(func() { db.Close() })
	g := &Gateway{db: db}
	if err := g.saveJobAnswer(t.Context(), 1, `{}`); err != nil || stub.calls.Load() != 2 {
		t.Fatalf("after %d attempts: %v", stub.calls.Load(), err)
	}
}
