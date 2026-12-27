// Package monitoring exposes the orchestrator's in-flight state to its operators.
package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"logos.local/orchestrator/identity"
)

type liveEntry struct {
	model              string
	start, first       time.Time
	prompt, completion int64
	estimated          bool
}

type Live struct {
	Secret  string
	mu      sync.Mutex
	version uint64
	entries map[string]liveEntry
	tags    map[string]map[*context.CancelFunc]bool
}

func (l *Live) Start(id, model string, estimated int64, at time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[string]liveEntry)
	}
	l.entries[id] = liveEntry{model: model, start: at, prompt: estimated, estimated: estimated > 0}
	l.version++
}
func (l *Live) Progress(id string, prompt, completion int64) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	row, ok := l.entries[id]
	if !ok {
		return
	}
	if prompt > 0 {
		row.prompt = prompt
		row.estimated = false
	}
	if completion > 0 && row.first.IsZero() {
		row.first = time.Now()
	}
	row.completion = completion
	if row != l.entries[id] {
		l.entries[id] = row
		l.version++
	}
}
func (l *Live) Finish(id string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.entries[id]; ok {
		delete(l.entries, id)
		l.version++
	}
}

type streamView struct {
	Request    string   `json:"request_id"`
	Model      *string  `json:"model_name"`
	Prompt     int64    `json:"prompt_tokens"`
	Estimated  bool     `json:"prompt_estimated"`
	Completion int64    `json:"completion_tokens"`
	Rate       *float64 `json:"tokens_per_second"`
	Elapsed    float64  `json:"elapsed_seconds"`
}

func (l *Live) snapshot(last uint64, force bool) (uint64, []streamView) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !force && last == l.version {
		return l.version, nil
	}
	now := time.Now()
	rows := make([]streamView, 0, len(l.entries))
	for id, v := range l.entries {
		row := streamView{Request: id, Prompt: v.prompt, Estimated: v.estimated, Completion: v.completion, Elapsed: now.Sub(v.start).Seconds()}
		if v.model != "" {
			row.Model = &v.model
		}
		if span := now.Sub(v.first).Seconds(); !v.first.IsZero() && span > 0.5 && v.completion > 0 {
			rate := float64(v.completion) / span
			row.Rate = &rate
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Request < rows[j].Request })
	return l.version, rows
}

func (l *Live) Tagged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := strings.TrimSpace(r.Header.Get("X-Logos-Client-Tag"))
		if tag == "" {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		l.mu.Lock()
		if l.tags == nil {
			l.tags = make(map[string]map[*context.CancelFunc]bool)
		}
		if l.tags[tag] == nil {
			l.tags[tag] = make(map[*context.CancelFunc]bool)
		}
		l.tags[tag][&cancel] = true
		l.mu.Unlock()
		defer func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			delete(l.tags[tag], &cancel)
			if len(l.tags[tag]) == 0 {
				delete(l.tags, tag)
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func encode(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func (l *Live) Routes(m *http.ServeMux) {
	allowed := func(w http.ResponseWriter, r *http.Request) bool {
		return identity.AuthorizeInternal(w, r, l.Secret, "Internal endpoint disabled")
	}
	m.HandleFunc("POST /internal/client_tags/cancel", func(w http.ResponseWriter, r *http.Request) {
		if !allowed(w, r) {
			return
		}
		var body struct {
			Tag string `json:"tag"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body) != nil || body.Tag == "" || utf8.RuneCountInString(body.Tag) > 200 {
			encode(w, 422, map[string]string{"detail": "Invalid client tag"})
			return
		}
		l.mu.Lock()
		count := len(l.tags[body.Tag])
		for stop := range l.tags[body.Tag] {
			(*stop)()
		}
		l.mu.Unlock()
		encode(w, 200, map[string]int{"cancelled": count})
	})
	m.HandleFunc("GET /internal/live_streams", func(w http.ResponseWriter, r *http.Request) {
		if allowed(w, r) {
			_, rows := l.snapshot(0, true)
			encode(w, 200, map[string]any{"streams": rows})
		}
	})
	m.HandleFunc("GET /internal/live_streams/stream", func(w http.ResponseWriter, r *http.Request) {
		if !allowed(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		var version uint64
		first := true
		for {
			current, rows := l.snapshot(version, first)
			version = current
			first = false
			if rows != nil {
				data, _ := json.Marshal(map[string]any{"streams": rows})
				if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
					return
				}
			} else if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if http.NewResponseController(w).Flush() != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
	})
}
