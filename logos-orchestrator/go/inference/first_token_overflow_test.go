package inference

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type blockedTokenLog chan struct{}

func (gate blockedTokenLog) Write(message []byte) (int, error) {
	<-gate
	return len(message), nil
}

func TestFirstTokenOverflowCannotDelayFirstChunkOnLogging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Container log output can stall at the same time as the database.
		gate := make(blockedTokenLog)
		defer log.SetOutput(log.Writer())
		log.SetOutput(gate)
		w := NewFirstTokenWriter(nil)
		for i := range cap(w.queue) {
			w.offer(int64(i)+1, time.Now())
		}
		dst := httptest.NewRecorder()
		at := time.Now()
		reply := streamResponse{dst: dst, usage: &tracking{chunkAt: at}, firstTokens: w, logID: 999}
		const first = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"
		done := make(chan error, 1)
		go func() { done <- reply.consume([]byte(first), 200, "text/event-stream") }()
		synctest.Wait()
		delivered := len(done) == 1
		close(gate)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !delivered {
			t.Error("stream waited for logging when the live queue was full")
		}
		if !dst.Flushed || dst.Body.String() != first || w.deferred.Load() != 1 || reply.usage.firstToken == nil || !reply.usage.firstToken.Equal(at) {
			t.Fatal("lost the first chunk, its timestamp or the deferral count")
		}
	})
}

func TestFirstTokenWriterKeepsSingleDrainWhileDriverIgnoresCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		calls := make(chan int64, 3)
		db := sql.OpenDB(&firstTokenSink{exec: func(ctx context.Context, id int64) error {
			calls <- id
			if id == 1 {
				close(started)
				<-release
			}
			return ctx.Err()
		}})
		defer db.Close()
		w := NewFirstTokenWriter(db)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		w.offer(1, time.Now())
		go func() { defer close(done); w.Run(ctx) }()
		<-started
		cancel()
		time.Sleep(time.Second)
		// New offers cannot start a second worker while the first is unwinding.
		w.offer(2, time.Now())
		w.offer(3, time.Now())
		synctest.Wait()
		select {
		case <-done:
			t.Error("writer returned with a live SQL call")
		default:
		}
		pending := len(w.queue)
		close(release)
		<-done
		if pending != 2 || len(calls) != 1 || <-calls != 1 {
			t.Fatalf("unexpected database work during shutdown, pending=%d", pending)
		}
	})
}

func TestFirstTokenWriterReportsAccumulatedOverflows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		defer log.SetOutput(log.Writer())
		log.SetOutput(&output)
		db := sql.OpenDB(&firstTokenSink{exec: func(context.Context, int64) error { return nil }})
		defer db.Close()
		w := NewFirstTokenWriter(db)
		for i := range cap(w.queue) + 3 {
			w.offer(int64(i)+1, time.Now())
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); w.Run(ctx) }()
		synctest.Wait()
		cancel()
		<-done
		if w.deferred.Load() != 3 || strings.Count(output.String(), "deferred to settlement") != 1 || !strings.Contains(output.String(), "deferred to settlement: 3") {
			t.Errorf("expected a single warning for three deferrals, got %q", output.String())
		}
	})
}
