package main

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"time"
)

// Keep the budget and ownership checks tied to the same Docker host.
func (w *worker) readEngineBudget(ctx context.Context) (engineInfo, error) {
	var info engineInfo
	if err := w.engine.request(ctx, "GET", "/info", nil, &info); err != nil {
		return engineInfo{}, err
	}
	host := int(info.MemTotal >> 20)
	if host <= 0 {
		return engineInfo{}, errors.New("the Docker engine did not provide a valid host memory budget")
	}
	w.hostMB, w.budgetMB = host, w.cfg.budgetMB
	if w.budgetMB <= 0 {
		w.budgetMB = int(float64(host) * max(0, min(w.cfg.hostShare, 1)))
	}
	return info, nil
}

// Each operation owns its hold. Settlement and cancellation may overlap
// for the same container and must never release each other's memory.
func (s *sessionManager) holdMemory(mb int) func() {
	if mb <= 0 {
		mb = s.w.cfg.defaultMB
	}
	s.mu.Lock()
	s.heldMB += mb
	s.mu.Unlock()
	return sync.OnceFunc(func() {
		s.mu.Lock()
		s.heldMB -= mb
		s.mu.Unlock()
	})
}

func (s *sessionManager) held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heldMB
}

// A lost transition reply does not authorize removal. Keep accounting for
// the container until Docker confirms that it no longer has live processes.
func (s *sessionManager) releaseWhenStopped(cid string, release func()) {
	if cid == "" {
		release()
		return
	}
	path := "/containers/" + url.PathEscape(cid) + "/json"
	s.tasks.Go(func() {
		defer release()
		for s.ctx.Err() == nil {
			var info struct{ State struct{ Status string } }
			err := s.w.engine.request(s.ctx, "GET", path, nil, &info)
			if statusIs(err, 404) {
				return
			}
			if err == nil {
				switch info.State.Status {
				case "created", "exited", "dead":
					return
				}
			}
			if wait(s.ctx, 5*time.Second) != nil {
				return
			}
		}
	})
}
