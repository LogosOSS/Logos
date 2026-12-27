package nightly

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestShutdownCallerCanLeaveWhileJobIsCleaningUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		jobCtx, stop := context.WithCancel(t.Context())
		defer stop()
		j := &manualJob{ctx: jobCtx, cancel: stop, done: make(chan struct{})}
		a := API{manualState: manualState{jobs: map[int64]*manualJob{1: j}}}
		returned := make(chan error, 1)
		go func() { returned <- a.Shutdown(caller) }()
		<-jobCtx.Done()
		synctest.Wait()
		if len(returned) != 0 {
			t.Fatal("shutdown returned before cleanup")
		}
		cancel()
		if err := <-returned; !errors.Is(err, context.Canceled) || !a.activeManualJob(1) {
			t.Fatalf("caller cancellation lost or job forgotten: %v", err)
		}
		go func() { returned <- a.Shutdown(t.Context()) }()
		synctest.Wait()
		if len(returned) != 0 {
			t.Fatal("second shutdown skipped active cleanup")
		}
		a.mu.Lock()
		delete(a.jobs, 1)
		close(j.done)
		a.mu.Unlock()
		if err := <-returned; err != nil {
			t.Fatal(err)
		}
		if err := a.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}
