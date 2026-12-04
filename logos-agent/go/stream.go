package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

type sessionWatcher struct {
	users int
	next  chan struct{}
}
type eventWatchers struct {
	mu       sync.Mutex
	sessions map[int64]*sessionWatcher
}

func (s *eventWatchers) watch(id int64) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[int64]*sessionWatcher)
	}
	w := s.sessions[id]
	if w == nil {
		w = &sessionWatcher{next: make(chan struct{})}
		s.sessions[id] = w
	}
	w.users++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.users--
		if w.users == 0 {
			delete(s.sessions, id)
		}
	}
}
func (s *eventWatchers) change(id int64) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id].next
}
func (s *eventWatchers) notify(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.sessions[id]; w != nil {
		close(w.next)
		w.next = make(chan struct{})
	}
}

func writeEvents(w io.Writer, rows []event, cursor *int64) error {
	for _, e := range rows {
		payload, err := json.Marshal(struct {
			ID      int64           `json:"id"`
			Time    time.Time       `json:"ts"`
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		}{e.ID, e.Time, e.Kind, e.Payload})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
			return err
		}
		*cursor = e.ID
	}
	return nil
}

// Subscribe before querying PostgreSQL. If a committed event arrives while the
// current page is being sent, the next iteration starts immediately. The timer
// also revisits the durable log after a missed or out-of-process notification.
func (a *agentAPI) stream(w http.ResponseWriter, ctx context.Context, id, after int64) {
	done := a.watchers.watch(id)
	defer done()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher := http.NewResponseController(w)
	if err := flusher.Flush(); err != nil {
		return
	}
	idle := 0
	for ctx.Err() == nil {
		next := a.watchers.change(id)
		rows, err := a.store.events(ctx, id, after, 200)
		if err != nil || writeEvents(w, rows, &after) != nil {
			return
		}
		if len(rows) == 0 {
			idle++
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
		} else {
			idle = 0
		}
		if err := flusher.Flush(); err != nil {
			return
		}
		session, err := a.store.session(ctx, id)
		if err != nil {
			return
		}
		if session.Status == "succeeded" || session.Status == "failed" || session.Status == "cancelled" {
			for {
				rows, err := a.store.events(ctx, id, after, 200)
				if err != nil || writeEvents(w, rows, &after) != nil {
					return
				}
				if len(rows) < 200 {
					break
				}
			}
			io.WriteString(w, "event: end\ndata: {}\n\n")
			flusher.Flush()
			return
		}
		if idle > 600 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-next:
		case <-time.After(2 * time.Second):
		}
	}
}
