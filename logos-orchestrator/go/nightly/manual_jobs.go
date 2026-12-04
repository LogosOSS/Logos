package nightly

import (
	"context"
	"sync"

	"logos.local/orchestrator/worker"
)

type manualState struct {
	mu   sync.Mutex
	jobs map[int64]*manualJob
}

type manualJob struct {
	cancel context.CancelFunc
	done   chan struct{}
	hold   *worker.BenchmarkReservation
}

func (a *API) activeManualJob(id int64) bool {
	a.manualState.mu.Lock()
	defer a.manualState.mu.Unlock()
	return a.manualState.jobs[id] != nil
}
