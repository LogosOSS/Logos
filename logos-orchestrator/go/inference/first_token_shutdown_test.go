package inference

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestPendingLiveUpdatesKeepSettlementTimestampsAtShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := sql.OpenDB(&firstTokenSink{exec: func(ctx context.Context, id int64) error { <-ctx.Done(); return ctx.Err() }})
		defer db.Close()
		w := NewFirstTokenWriter(db)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		done := make(chan struct{})
		go func() { defer close(done); w.Run(ctx) }()
		var replies []*streamResponse
		for i := range 3 {
			at := time.Unix(int64(10+i), 0)
			s := &streamResponse{dst: httptest.NewRecorder(), usage: &tracking{chunkAt: at}, firstTokens: w, logID: int64(i + 1)}
			if err := s.consume([]byte("data: [DONE]\n\n"), 200, "text/event-stream"); err != nil {
				t.Fatal(err)
			}
			replies = append(replies, s)
		}
		synctest.Wait()
		if len(w.queue) != 2 {
			t.Fatalf("expected two pending updates, got %d", len(w.queue))
		}
		stop()
		<-done
		for i, s := range replies {
			if got := s.usage.observation.firstToken; got == nil || !got.Equal(time.Unix(int64(10+i), 0)) {
				t.Fatalf("lost settlement timestamp for %d", i)
			}
		}
	})
}

func TestFirstTokenWriterContinuesAndStopsWithBlockedLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(blockedTokenLog)
		defer log.SetOutput(log.Writer())
		log.SetOutput(gate)
		db := sql.OpenDB(&firstTokenSink{exec: func(context.Context, int64) error { return errors.New("live update failed") }})
		defer db.Close()
		w := NewFirstTokenWriter(db)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		done := make(chan struct{})
		go func() { defer close(done); w.Run(ctx) }()
		w.offer(1, time.Now())
		synctest.Wait()
		for id := int64(2); id <= 32; id++ {
			w.offer(id, time.Now())
		}
		synctest.Wait()
		stop()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("log output kept the writer in the shutdown group")
		}
		if n := w.deferred.Load(); n != 32 {
			t.Errorf("writer stopped at %d of 32 updates", n)
		}
		close(gate)
		<-done
		synctest.Wait()
	})
}
