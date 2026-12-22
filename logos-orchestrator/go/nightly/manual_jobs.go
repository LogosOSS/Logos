package nightly

import (
	"context"
	"sync"

	"logos.local/orchestrator/worker"
)

type manualState struct {
	stopping bool
	mu       sync.Mutex
	jobs     map[int64]*manualJob
}

type benchmarkTarget struct {
	target
	ProviderName, Endpoint, Credential string
}

type manualJob struct {
	progress *sampleProgress
	baseline data
	recheck  *p95Capture
	ctx      context.Context
	target   benchmarkTarget
	cancel   context.CancelFunc
	done     chan struct{}
	hold     *worker.BenchmarkReservation
}

func (a *API) activeManualJob(id int64) bool {
	a.manualState.mu.Lock()
	defer a.manualState.mu.Unlock()
	return a.manualState.jobs[id] != nil
}
