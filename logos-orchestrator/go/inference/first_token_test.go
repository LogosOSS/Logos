package inference

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A connector keeps the actual database/sql cancellation and timeout
// behavior while letting the test pause individual writes without a server.
type firstTokenSink struct {
	driver.Conn
	exec func(context.Context, int64) error
}

func (s *firstTokenSink) Driver() driver.Driver                        { return nil }
func (s *firstTokenSink) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *firstTokenSink) Close() error                                 { return nil }
func (s *firstTokenSink) ExecContext(ctx context.Context, _ string, args []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), s.exec(ctx, args[0].Value.(int64))
}

func TestFirstTokenWriterContinuesInOrderAfterFailureAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var written, want []int64
		db := sql.OpenDB(&firstTokenSink{exec: func(ctx context.Context, id int64) error {
			switch id {
			case 3:
				return errors.New("write failed")
			case 4:
				<-ctx.Done()
				return ctx.Err()
			}
			written = append(written, id)
			return nil
		}})
		defer db.Close()
		w := NewFirstTokenWriter(db)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i := int64(1); i <= 52; i++ {
			w.offer(i, time.Now())
			if i != 3 && i != 4 {
				want = append(want, i)
			}
		}
		done := make(chan struct{})
		go func() { defer close(done); w.Run(ctx) }()
		synctest.Wait()
		if len(w.queue) != 48 || w.deferred.Load() != 1 {
			t.Fatalf("pending before timeout=%d, deferred=%d", len(w.queue), w.deferred.Load())
		}
		time.Sleep(251 * time.Millisecond)
		synctest.Wait()
		cancel()
		<-done
		if !slices.Equal(written, want) || len(w.queue) != 0 || w.deferred.Load() != 2 {
			t.Fatalf("writes=%v, pending=%d, deferred=%d", written, len(w.queue), w.deferred.Load())
		}
	})
}

func TestFirstTokenWriterStopsWhenIdleOrStalled(t *testing.T) {
	for _, name := range []string{"idle", "blocked with full queue"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts int
				db := sql.OpenDB(&firstTokenSink{exec: func(ctx context.Context, id int64) error {
					attempts++
					<-ctx.Done()
					return ctx.Err()
				}})
				defer db.Close()
				w := NewFirstTokenWriter(db)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				go func() { defer close(done); w.Run(ctx) }()
				synctest.Wait()
				expected := 0
				if name != "idle" {
					w.offer(1, time.Now())
					synctest.Wait()
					for i := range cap(w.queue) + 1 {
						w.offer(int64(i)+2, time.Now())
					}
					if len(w.queue) != cap(w.queue) || w.deferred.Load() != 1 {
						t.Fatal("overflow was not deferred")
					}
					expected = 1
				}
				start := time.Now()
				cancel()
				<-done
				if elapsed := time.Since(start); elapsed != 0 || attempts != expected {
					t.Fatalf("shutdown while %s took %v, attempts=%d", name, elapsed, attempts)
				}
			})
		})
	}
}
