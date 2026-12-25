package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestTruncatedSleepResponsesCountAsTransportFailures(t *testing.T) {
	e, l := observedTestLane()
	prev := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prev })
	http.DefaultTransport = statusTransport(func(req *http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(`{"is_sleeping":true}`), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(body), Header: make(http.Header)}, nil
	})
	for range 3 {
		sleeping, err := probeSleep(t.Context(), l.port)
		if err == nil || sleeping != nil {
			t.Fatal("truncated response changed state")
		}
		e.applyLaneObservation(e.endpoints()[0], laneObservation{at: time.Now()}, err, sleeping)
	}
	if l.sleeping != "awake" || l.livenessFailures != 3 || l.stuckSince.IsZero() {
		t.Errorf("state=%s failures=%d recovery armed=%v", l.sleeping, l.livenessFailures, !l.stuckSince.IsZero())
	}
}
