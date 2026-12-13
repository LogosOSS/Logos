package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGPUContextRefreshIsScopedAndDoesNotBlock(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	start, release := make(chan struct{}), make(chan struct{})
	g := newGPUWindows(ctx, "http://orchestrator", "private", roundTrip(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) != 1 {
			t.Error("duplicate coordinator refresh")
		}
		if r.URL.Path != "/internal/model_context_windows" || r.Header.Get("Authorization") != "Bearer private" {
			t.Error("invalid coordinator request")
		}
		close(start)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"stats":{"worker":{"current_min":600,"current_max":1200,"overall":2000}}}`))}, nil
	}))
	m := catalogEntry{deployment: deployment{name: "worker"}, cloud: true, allGranted: true}
	g.overlay(&m)
	m.local = true
	m.allGranted = false
	g.overlay(&m)
	if calls.Load() != 0 {
		t.Fatal("cloud-only or restricted grants triggered a coordinator request")
	}
	m.allGranted = true
	m.overall = 1800
	g.overlay(&m)
	select {
	case <-start:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	if m.minimum != 0 || m.overall != 1800 {
		t.Fatal("request waited for coordinator")
	}
	g.overlay(&m)
	close(release)
	deadline := time.After(time.Second)
	for m.minimum == 0 {
		select {
		case <-deadline:
			t.Fatal("live windows not published")
		case <-time.After(time.Millisecond):
		}
		g.overlay(&m)
	}
	if m.minimum != 600 || m.current != 1200 || m.overall != 2000 {
		t.Fatalf("incorrect live windows %+v", m)
	}
}
