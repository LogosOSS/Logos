package monitoring

import (
	"container/list"
	"maps"
	"net/http"
	"sync"
	"time"

	"logos.local/orchestrator/identity"
)

type Span struct {
	Total int64 `json:"total_ns"`
	Count int64 `json:"count"`
}
type Trace struct {
	Start  int64           `json:"t0_ns"`
	End    int64           `json:"end_ns"`
	Phases map[string]Span `json:"phases"`
	id     string
}

type Traces struct {
	Enabled bool
	Secret  string
	mu      sync.Mutex
	byID    map[string]*list.Element
	order   list.List
	origin  time.Time
}

// A trace records only durations. Taking it removes it, including on an early poll.
func (s *Traces) Begin(id string, at time.Time) *Trace {
	if s == nil || !s.Enabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]*list.Element)
		s.origin = at
	}
	if old := s.byID[id]; old != nil {
		s.order.Remove(old)
	}
	t := &Trace{id: id, Start: 1 + at.Sub(s.origin).Nanoseconds(), Phases: make(map[string]Span)}
	s.byID[id] = s.order.PushBack(t)
	if s.order.Len() > 2048 {
		old := s.order.Front()
		delete(s.byID, old.Value.(*Trace).id)
		s.order.Remove(old)
	}
	return t
}
func (s *Traces) Add(t *Trace, name string, total time.Duration, count int64) {
	if t == nil || count <= 0 || total < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := t.Phases[name]
	p.Count += count
	p.Total += total.Nanoseconds()
	t.Phases[name] = p
}
func (s *Traces) Finish(t *Trace) {
	if t != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		t.End = 1 + time.Since(s.origin).Nanoseconds()
	}
}
func (s *Traces) Routes(m *http.ServeMux) {
	allowed := func(w http.ResponseWriter, r *http.Request) bool {
		return identity.AuthorizeInternal(w, r, s.Secret, "Perf trace endpoint disabled")
	}
	m.HandleFunc("GET /internal/perf_trace/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !allowed(w, r) {
			return
		}
		id := r.PathValue("id")
		s.mu.Lock()
		e := s.byID[id]
		if e == nil {
			s.mu.Unlock()
			encode(w, 404, map[string]string{"detail": "No perf trace for request (tracing disabled or already taken)"})
			return
		}
		delete(s.byID, id)
		s.order.Remove(e)
		trace := *(e.Value.(*Trace))
		trace.Phases = maps.Clone(trace.Phases)
		s.mu.Unlock()
		encode(w, 200, trace)
	})
	m.HandleFunc("DELETE /internal/perf_trace", func(w http.ResponseWriter, r *http.Request) {
		if !allowed(w, r) {
			return
		}
		s.mu.Lock()
		clear(s.byID)
		s.order.Init()
		s.mu.Unlock()
		encode(w, 200, map[string]string{"status": "ok"})
	})
}
