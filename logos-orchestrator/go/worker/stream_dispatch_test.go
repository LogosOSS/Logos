package worker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestCancelledStreamWaitingForWriterReleasesLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer s.stop(ErrOffline)
		lanes := []any{map[string]any{"lane_id": "serve", "model": "m", "runtime_state": "loaded"}}
		if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, map[string]any{"lanes": lanes})}); err != nil {
			t.Fatal(err)
		}
		lease, err := r.AcquireWarm(t.Context(), []int64{1}, "m", 1)
		if err != nil {
			t.Fatal(err)
		}
		s.writing <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var sent bool
		go func() {
			defer lease.Release()
			sent, err = lease.StreamHTTP(ctx, nil, time.Minute, nil)
		}()
		synctest.Wait()
		if len(s.streams) != 1 || s.bookedModels["m"] != 1 {
			t.Fatal("stream did not wait for writer")
		}
		cancel()
		synctest.Wait()
		if sent || !errors.Is(err, context.Canceled) || len(s.streams) != 0 || len(s.bookedModels) != 0 || len(s.warm.active) != 0 {
			t.Fatalf("sent=%t err=%v streams=%d booked=%v active=%v", sent, err, len(s.streams), s.bookedModels, s.warm.active)
		}
		<-s.writing
	})
}
