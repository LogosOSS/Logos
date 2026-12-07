package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type liveWindow struct {
	Min     int `json:"current_min"`
	Max     int `json:"current_max"`
	Overall int `json:"overall"`
}

// The GPU coordinator alone knows the current lane sizes. Refresh at most
// once per interval and let a catalog request return its measured DB values
// immediately, including when the coordinator is offline.
type gpuWindows struct {
	sync.Mutex
	ctx                   context.Context
	endpoint, secret      string
	client                http.Client
	refreshAt, validUntil time.Time
	current               map[string]liveWindow
}

func newGPUWindows(ctx context.Context, base, secret string, transport http.RoundTripper) *gpuWindows {
	if base == "" || secret == "" {
		return nil
	}
	return &gpuWindows{ctx: ctx, endpoint: strings.TrimRight(base, "/") + "/internal/model_context_windows", secret: secret,
		client: http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (g *gpuWindows) overlay(item *catalogEntry) {
	if g == nil || !item.local || !item.allGranted {
		return
	}
	g.Lock()
	defer g.Unlock()
	now := time.Now()
	if now.After(g.refreshAt) && g.ctx.Err() == nil {
		g.refreshAt = now.Add(5 * time.Second)
		go g.refresh()
	}
	if now.Before(g.validUntil) {
		win := g.current[item.name]
		if win.Min > 0 && (item.minimum == 0 || win.Min < item.minimum) {
			item.minimum = win.Min
		}
		item.current = max(item.current, win.Max)
		item.overall = max(item.overall, win.Overall)
	}
}
func (g *gpuWindows) refresh() {
	req, err := http.NewRequestWithContext(g.ctx, http.MethodGet, g.endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+g.secret)
	res, err := g.client.Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return
	}
	var snapshot struct{ Stats map[string]liveWindow }
	raw, err := io.ReadAll(io.LimitReader(res.Body, (4<<20)+1))
	if err != nil || len(raw) > 4<<20 || json.Unmarshal(raw, &snapshot) != nil || snapshot.Stats == nil {
		return
	}
	g.Lock()
	g.current = snapshot.Stats
	g.validUntil = time.Now().Add(15 * time.Second)
	g.Unlock()
}
