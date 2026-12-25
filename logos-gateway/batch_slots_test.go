package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A line can have a batch slot while every HTTP slot is occupied. No
// ownership decision taken before the second wait can authorize a call.
func TestQueueWaitsForGatewayBeforeAdmission(t *testing.T) {
	t.Setenv("LOGOS_GATEWAY_ASYNC_TIMEOUT_MS", "100")
	for _, tc := range []struct {
		name          string
		checks, calls int32
		status        int
		err           error
	}{
		{"available", 1, 1, 200, nil},
		{"lease lost", 1, 0, 0, sql.ErrNoRows},
		{"checkpoint arrived", 1, 0, 0, nil},
		{"cancelled", 0, 0, 0, nil},
		{"timeout", 1, 0, 504, nil},
		{"retry", 2, 2, 200, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &Gateway{maxInFlight: 1}
				if !g.tryAcquire() {
					t.Fatal("could not occupy gateway")
				}
				slots := make(chan struct{}, 1)
				ctx := t.Context()
				admit, stop := context.WithCancel(ctx)
				defer stop()
				b := queueLease{deadline: time.Now().Add(time.Hour)}
				line := queueLine{customID: "item", body: []byte("{}")}
				var checks, calls atomic.Int32
				check := func(context.Context, queueLease, string) (bool, error) {
					checks.Add(1)
					return tc.name != "checkpoint arrived" && tc.err == nil, tc.err
				}
				dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
					if g.inFlight.Load() != 1 || len(slots) != 1 {
						t.Error("dispatch needs one slot of each kind")
					}
					if calls.Add(1) == 1 && tc.name == "retry" {
						return http.StatusTooManyRequests, nil, http.Header{"Retry-After": {"0.05"}}
					}
					return http.StatusOK, []byte("{}"), nil
				}
				done := make(chan struct{})
				var reply *queueReply
				var err error
				go func() {
					defer close(done)
					reply, err = g.runQueueLine(ctx, admit, b, line, slots, check, dispatch)
				}()
				synctest.Wait()
				if checks.Load() != 0 || calls.Load() != 0 || len(slots) != 1 {
					t.Fatal("admitted before gateway capacity was available")
				}
				if tc.name == "cancelled" {
					stop()
				}
				if tc.name == "timeout" || tc.name == "cancelled" {
					<-done
					if g.inFlight.Load() != 1 {
						t.Fatal("released another request's slot")
					}
				}
				g.release()
				if tc.name == "retry" {
					time.Sleep(30 * time.Millisecond)
					synctest.Wait()
					if g.inFlight.Load() != 0 || len(slots) != 0 || calls.Load() != 1 {
						t.Fatal("held capacity during rate-limit backoff")
					}
				}
				<-done
				if g.inFlight.Load() != 0 || len(slots) != 0 {
					t.Fatal("slot leak")
				}
				if !errors.Is(err, tc.err) || checks.Load() != tc.checks || calls.Load() != tc.calls {
					t.Fatalf("checks=%d calls=%d err=%v", checks.Load(), calls.Load(), err)
				}
				if (reply == nil) != (tc.status == 0) || reply != nil && reply.status != tc.status {
					t.Fatalf("reply=%v want status %d", reply, tc.status)
				}
			})
		})
	}
}
