package monitoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func hit(m http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	return w
}
func TestLiveViewsAndTaggedCancellation(t *testing.T) {
	live := &Live{Secret: "fixture"}
	m := http.NewServeMux()
	live.Routes(m)
	live.Start("one", "model", 11, time.Now().Add(-time.Second))
	if res := hit(m, "GET", "/internal/live_streams", "bad", ""); res.Code != 401 {
		t.Fatal(res.Code)
	}
	res := hit(m, "GET", "/internal/live_streams", "fixture", "")
	var snapshot struct {
		Rows []streamView `json:"streams"`
	}
	if json.Unmarshal(res.Body.Bytes(), &snapshot) != nil || len(snapshot.Rows) != 1 || snapshot.Rows[0].Prompt != 11 || !snapshot.Rows[0].Estimated || snapshot.Rows[0].Rate != nil {
		t.Fatal(res.Body.String())
	}
	live.Progress("one", 20, 3)
	v, rows := live.snapshot(0, true)
	if rows[0].Estimated || rows[0].Prompt != 20 || rows[0].Completion != 3 {
		t.Fatal(rows)
	}
	if _, rows = live.snapshot(v, false); rows != nil {
		t.Fatal("unchanged live view")
	}
	live.Finish("one")
	_, rows = live.snapshot(v, false)
	if rows == nil || len(rows) != 0 {
		t.Fatal(rows)
	}
	sse := httptest.NewRequest("GET", "/internal/live_streams/stream", nil)
	sse.Header.Set("Authorization", "fixture")
	ctx, stop := context.WithCancel(sse.Context())
	stop()
	out := httptest.NewRecorder()
	m.ServeHTTP(out, sse.WithContext(ctx))
	if !strings.Contains(out.Body.String(), "data: {\"streams\":[]}\n\n") {
		t.Fatal(out.Body.String())
	}
	arrived := make(chan struct{}, 3)
	done := make(chan struct{}, 3)
	handler := live.Tagged(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-r.Context().Done()
		done <- struct{}{}
	}))
	ctxAll, finish := context.WithTimeout(t.Context(), 2*time.Second)
	defer finish()
	var wg sync.WaitGroup
	for _, tag := range []string{"abc", "abc", "xyz"} {
		wg.Go(func() {
			q := httptest.NewRequest("POST", "/v1/completions", nil).WithContext(ctxAll)
			q.Header.Set("X-Logos-Client-Tag", tag)
			handler.ServeHTTP(httptest.NewRecorder(), q)
		})
	}
	for range 3 {
		<-arrived
	}
	if res := hit(m, "POST", "/internal/client_tags/cancel", "fixture", `{"tag":"abc"}`); res.Code != 200 || !strings.Contains(res.Body.String(), `"cancelled":2`) {
		t.Fatal(res.Body.String())
	}
	for range 2 {
		select {
		case <-done:
		case <-ctxAll.Done():
			t.Fatal("tagged calls stayed active")
		}
	}
	select {
	case <-done:
		t.Fatal("cancelled unrelated call")
	default:
	}
	finish()
	wg.Wait()
}

func TestTraceCanBeConsumedOnceAndEvictsOldRecords(t *testing.T) {
	traces := &Traces{Secret: "fixture", Enabled: true}
	m := http.NewServeMux()
	traces.Routes(m)
	t0 := time.Now()
	first := traces.Begin("first", t0)
	traces.Add(first, "rpc", 12, 1)
	traces.Add(first, "rpc", 3, 1)
	traces.Finish(first)
	if w := hit(m, "GET", "/internal/perf_trace/first", "bad", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	w := hit(m, "GET", "/internal/perf_trace/first", "fixture", "")
	var data Trace
	if json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Phases["rpc"] != (Span{15, 2}) || data.End < data.Start {
		t.Fatal(w.Body.String())
	}
	if w = hit(m, "GET", "/internal/perf_trace/first", "fixture", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
	traces.Begin("oldest", t0)
	for i := range 2048 {
		traces.Begin(string(rune(i)), t0)
	}
	if len(traces.byID) != 2048 || traces.byID["oldest"] != nil {
		t.Fatal("unbounded trace retention")
	}
	if w = hit(m, "DELETE", "/internal/perf_trace", "fixture", ""); w.Code != 200 || traces.order.Len() != 0 {
		t.Fatal(w.Code)
	}
}
