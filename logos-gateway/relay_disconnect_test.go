package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type failedResponseWriter struct {
	*httptest.ResponseRecorder
	writeErr, flushErr error
}

func (w *failedResponseWriter) Write(b []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(b)
}
func (w *failedResponseWriter) FlushError() error { return w.flushErr }

func TestRelayReportsDisconnectedJSONAndOpaqueTransfers(t *testing.T) {
	g := &Gateway{}
	broken := errors.New("destination closed")
	for _, tc := range []struct {
		media     string
		failFlush bool
	}{{"json", false}, {"audio", false}, {"audio", true}} {
		w := &failedResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		if tc.failFlush {
			w.flushErr = broken
		} else {
			w.writeErr = broken
		}
		ctx, cancel := context.WithCancel(t.Context())
		c := capture{}
		ts := timing{}
		// An empty queue after the final chunk flushes the last response bytes.
		chunks := make(chan *readChunk, 1)
		chunks <- &readChunk{data: []byte(`{"partial":"body"}`), err: io.EOF}
		close(chunks)
		up := &upstreamReader{ctx: ctx, chunks: chunks}
		var err error
		if tc.media == "json" {
			err = g.relayJSON(ctx, w, deployment{}, up, &c, &ts, false, nil)
		} else {
			err = g.relayOpaque(ctx, w, deployment{}, up, &c, &ts, false)
		}
		cancel()
		if !errors.Is(err, broken) || len(c.responseBody) > 0 {
			t.Fatalf("%+v returned %v, captured body on billing-only request: %t", tc, err, len(c.responseBody) > 0)
		}
	}
}
func TestStreamWriterDetachesOnceAndPreservesCallerCancellation(t *testing.T) {
	failure := errors.New("downstream disconnected")
	for _, onFlush := range []bool{true, false} {
		rec := &failedResponseWriter{ResponseRecorder: httptest.NewRecorder()}
		if onFlush {
			rec.flushErr = failure
		} else {
			rec.writeErr = failure
		}
		detaches := 0
		w := streamWriter{w: rec, client: t.Context(), onDisconnect: func() { detaches++ }}
		w.write([]byte("initial"), true)
		w.write([]byte("another"), false)
		if !w.detached || detaches != 1 || strings.Contains(rec.Body.String(), "another") {
			t.Fatalf("detaches=%d body=%q", detaches, rec.Body.String())
		}
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(failure)
	rd := readUpstream(ctx, http.NoBody)
	if _, err := rd.Read(make([]byte, 8)); !errors.Is(err, failure) {
		t.Fatalf("reader lost cancellation cause: %v", err)
	}
}
