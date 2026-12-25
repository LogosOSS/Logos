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
		var timing StreamTiming
		go func() {
			defer lease.Release()
			timing, err = lease.StreamHTTP(ctx, nil, time.Minute, nil)
		}()
		synctest.Wait()
		if len(s.streams) != 1 || s.bookedModels["m"] != 1 {
			t.Fatal("stream did not wait for writer")
		}
		cancel()
		synctest.Wait()
		if !timing.Sent.IsZero() || !timing.Ended.IsZero() || !errors.Is(err, context.Canceled) || len(s.streams) != 0 || len(s.bookedModels) != 0 || len(s.warm.active) != 0 {
			t.Fatalf("timing=%+v err=%v streams=%d booked=%v active=%v", timing, err, len(s.streams), s.bookedModels, s.warm.active)
		}
		<-s.writing
	})
}

func TestStreamReaderTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		s := &session{life: t.Context()}
		q := &commandStream{events: make(chan streamEvent, 4)}
		push := func(f Frame) time.Time {
			t.Helper()
			if err := r.enqueue(s, q, f); err != nil {
				t.Fatal(err)
			}
			return time.Now()
		}
		chunk := Frame{Type: "stream_chunk", Chunk: "eA=="}
		push(chunk)
		// The reader can receive a reply before the write goroutine resumes.
		time.Sleep(time.Second)
		q.timing.Sent = time.Now()
		time.Sleep(time.Second)
		second := push(chunk)
		time.Sleep(time.Second)
		failure := push(Frame{Type: "stream_end", StatusCode: 504})
		var arrivals []time.Time
		err := r.consumeStream(t.Context(), s, q, time.Minute, func(chunk StreamChunk) error {
			time.Sleep(time.Second)
			arrivals = append(arrivals, chunk.Arrived)
			return nil
		})
		if err == nil || len(arrivals) != 2 || arrivals[0] != q.timing.Sent || arrivals[1] != second || q.timing.Ended != failure {
			t.Fatal("consumer delays altered upstream timing", arrivals, q.timing, err)
		}
	})
}

func TestDisconnectTimeExcludesClientBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
		if err != nil {
			t.Fatal(err)
		}
		q := &commandStream{events: make(chan streamEvent, 2)}
		q.timing.Sent = time.Now()
		if err := r.enqueue(s, q, Frame{Type: "stream_chunk", Chunk: "eA=="}); err != nil {
			t.Fatal(err)
		}
		var lost time.Time
		err = r.consumeStream(t.Context(), s, q, time.Minute, func(StreamChunk) error {
			time.Sleep(time.Second)
			lost = time.Now()
			s.stop(ErrOffline)
			time.Sleep(time.Second)
			return nil
		})
		if !errors.Is(err, ErrOffline) || lost.IsZero() || q.timing.Ended != lost {
			t.Fatal("consumer included time after disconnect", lost, q.timing.Ended, err)
		}
	})
}
