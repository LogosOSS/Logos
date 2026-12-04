package nightly

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"
)

type sampleProgress struct {
	mu                      sync.Mutex
	total, completed, index int
	last                    time.Time
}

func (a *API) manualProgress(id int64) (done, total int, last time.Time, measuring bool) {
	a.mu.Lock()
	job := a.jobs[id]
	var p *sampleProgress
	if job != nil {
		p = job.progress
	}
	a.mu.Unlock()
	if p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.completed, p.total, p.last, true
	}
	return 0, 0, time.Time{}, false
}

type observedResponse struct {
	http.ResponseWriter
	state                           *sampleProgress
	completed                       func()
	pending                         []byte
	status                          int
	finished, terminal, failed, ack bool
}

func (w *observedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *observedResponse) WriteHeader(code int)        { w.status = code; w.ResponseWriter.WriteHeader(code) }
func (w *observedResponse) Write(chunk []byte) (int, error) {
	original := chunk
	if w.status == 0 {
		w.status = 200
	}
	if w.status == 200 && !w.ack && !w.failed {
		if bytes.HasPrefix([]byte(w.Header().Get("Content-Type")), []byte("application/json")) {
			var p data
			if json.Unmarshal(chunk, &p) == nil && len(arr(p["choices"])) > 0 && p["error"] == nil {
				w.finished, w.terminal = true, true
			}
		} else {
			for len(chunk) > 0 {
				line, rest, found := bytes.Cut(chunk, []byte{'\n'})
				if len(w.pending)+len(line) > 8<<20 {
					w.failed = true
					break
				}
				if !found {
					w.pending = append(w.pending, line...)
					break
				}
				if len(w.pending) > 0 {
					w.pending = append(w.pending, line...)
					w.event(w.pending)
					w.pending = w.pending[:0]
				} else {
					w.event(line)
				}
				chunk = rest
			}
		}
		if w.finished && w.terminal && !w.failed {
			w.ack = true
			w.state.mu.Lock()
			w.state.last = time.Now()
			w.state.completed = min(w.state.completed+1, w.state.total)
			w.state.mu.Unlock()
			w.completed()
		}
	}
	return w.ResponseWriter.Write(original)
}
func (w *observedResponse) event(line []byte) {
	part, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	part = bytes.TrimSpace(part)
	if bytes.Equal(part, []byte("[DONE]")) {
		w.terminal = true
		return
	}
	var e data
	if json.Unmarshal(part, &e) != nil {
		return
	}
	w.failed = w.failed || e["error"] != nil || e["type"] == "error"
	tokens := false
	switch e["type"] {
	case "message_stop":
		w.terminal = true
	case "message_delta":
		w.finished = w.finished || slices.Contains([]string{"end_turn", "stop_sequence", "tool_use"}, str(sub(e, "delta", "stop_reason")))
	case "content_block_delta":
		d := obj(e["delta"])
		tokens = str(d["text"]) != "" || str(d["thinking"]) != "" || str(d["partial_json"]) != ""
	}
	for _, c := range arr(e["choices"]) {
		choice := obj(c)
		w.finished = w.finished || choice["finish_reason"] != nil
		d := obj(choice["delta"])
		tokens = tokens || str(d["content"]) != "" || str(d["reasoning_content"]) != "" || len(arr(d["tool_calls"])) > 0
	}
	if tokens {
		w.state.mu.Lock()
		w.state.last = time.Now()
		w.state.mu.Unlock()
	}
}
func (a *API) observeMeasurement(w http.ResponseWriter, id int64, j *manualJob) http.ResponseWriter {
	a.mu.Lock()
	p := j.progress
	a.mu.Unlock()
	if p == nil {
		return w
	}
	return &observedResponse{ResponseWriter: w, state: p, completed: func() {
		a.mu.Lock()
		same := j.progress == p
		a.mu.Unlock()
		if !same {
			return
		}
		ctx, cancel := context.WithTimeout(j.ctx, 2*time.Second)
		defer cancel()
		_, _ = a.DB.ExecContext(ctx, `UPDATE jobs SET result_payload=jsonb_set(result_payload,'{completed_samples}',to_jsonb(least(coalesce((result_payload->>'completed_samples')::int,0)+1,(result_payload->>'total_samples')::int))) WHERE id=$1 AND environment='model-provider-benchmark' AND status='running' AND result_payload->>'stage'='benchmarking' AND coalesce((result_payload->>'run_index')::int,0)=$2`, id, p.index)
	}}
}
