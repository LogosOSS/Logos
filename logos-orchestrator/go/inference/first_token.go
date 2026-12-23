package inference

import (
	"context"
	"database/sql"
	"log"
	"sync/atomic"
	"time"
)

// FirstTokenWriter makes the first chunk visible in pending request logs.
// A slow database must never hold up a stream. Settlement always writes
// the same timestamp, including when a live update could not be queued.
type FirstTokenWriter struct {
	db       *sql.DB
	queue    chan firstToken
	deferred atomic.Uint64
}

type firstToken struct {
	id int64
	at time.Time
}

func NewFirstTokenWriter(db *sql.DB) *FirstTokenWriter {
	return &FirstTokenWriter{db: db, queue: make(chan firstToken, 128)}
}

func (w *FirstTokenWriter) offer(id int64, at time.Time) {
	if w == nil {
		return
	}
	select {
	case w.queue <- firstToken{id, at}:
	default:
		w.deferred.Add(1)
	}
}

func (w *FirstTokenWriter) Run(ctx context.Context) {
	// One reporter and one pending warning bound resources even if the
	// container log sink stalls. Only database writes must finish on shutdown.
	reports := make(chan uint64, 1)
	defer close(reports)
	go func() {
		for n := range reports {
			log.Printf("first-token updates deferred to settlement: %d", n)
		}
	}()
	nextReport := uint64(1)
	for {
		select {
		case <-ctx.Done():
			return
		case token := <-w.queue:
			err := w.update(ctx, token)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				w.deferred.Add(1)
			}
			if n := w.deferred.Load(); n >= nextReport {
				select {
				case reports <- n:
					nextReport = 2 * n
				default:
					// Retry with the accumulated count on the next update.
				}
			}
		}
	}
}

func (w *FirstTokenWriter) update(ctx context.Context, token firstToken) error {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, err := w.db.ExecContext(ctx, `UPDATE log_entry SET time_at_first_token=$2
 WHERE id=$1 AND time_at_first_token IS NULL AND result_status IS NULL AND timestamp_response IS NULL`, token.id, token.at)
	return err
}
