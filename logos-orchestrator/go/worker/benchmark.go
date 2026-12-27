package worker

import (
	"context"
	"errors"
	"time"
)

var ErrBenchmarkOwner = errors.New("the benchmark no longer owns the worker model lanes")
var ErrBenchmarkBusy = errors.New("a benchmark still owns this worker")

type benchmarkGuardKey struct{}

// BenchmarkReservation binds a benchmark's authority to one live worker connection.
// A nightly parent can retain the hold between individual measurement jobs.
type BenchmarkReservation struct {
	r      *Registry
	s      *session
	owner  int64
	model  string
	lane   string
	parent *BenchmarkReservation
}

func (r *Registry) ReserveBenchmark(provider int64, sessionID, model string, owner int64, parent *BenchmarkReservation) (*BenchmarkReservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, e := r.active(provider)
	if e != nil {
		return nil, e
	}
	if s.ID != sessionID || !s.HasStatus || model == "" || s.deletedModels[model] || owner == 0 {
		return nil, ErrBenchmarkOwner
	}
	if parent != nil {
		if s.benchmark != parent || parent.owner >= 0 || owner <= 0 || parent.model != "*" && parent.model != model {
			return nil, ErrBenchmarkOwner
		}
	} else if s.benchmark != nil || r.journalHeldLocked(provider, model, "", owner) {
		return nil, ErrBenchmarkBusy
	}
	hold := &BenchmarkReservation{r: r, s: s, owner: owner, model: model, parent: parent}
	if parent != nil {
		hold.lane = parent.lane
	}
	s.benchmark = hold
	r.wakeScheduler()
	return hold, nil
}

func (b *BenchmarkReservation) Pin(lane string) error {
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	if b.r.sessions[b.s.Provider] != b.s || b.s.benchmark != b || b.owner >= 0 || lane == "" {
		return ErrBenchmarkOwner
	}
	b.lane = lane
	b.r.wakeScheduler()
	return nil
}

func (b *BenchmarkReservation) Release() {
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	if b.s.benchmark == b {
		b.s.benchmark = b.parent
	} else if child := b.s.benchmark; child != nil && child.parent == b { // Closing the parent revokes the child as well.
		b.s.benchmark = nil
	}
	b.r.wakeScheduler()
}

func (r *Registry) benchmarkHeldLocked(provider int64, model, lane string) bool {
	if r.journalHeldLocked(provider, model, lane, 0) {
		return true
	}
	s := r.sessions[provider]
	if s == nil {
		return false
	}
	for b := s.benchmark; b != nil; b = b.parent {
		if model == "" && lane == "" || b.model == "*" || model == b.model || lane != "" && lane == b.lane {
			return true
		}
	}
	return false
}

// Context carries the in-process reservation after the private HTTP endpoint has
// verified the job's HMAC and active database record. It is never read from a header.
func (b *BenchmarkReservation) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, benchmarkGuardKey{}, b)
}

func (r *Registry) benchmarkAllows(s *session, model, lane string, permit *BenchmarkReservation) bool {
	if s.deletedModels[model] {
		return false
	}
	if permit != nil {
		return permit.r == r && permit.s == s && permit == s.benchmark && permit.owner > 0 && permit.model == model && (lane == "" || permit.lane == "" || lane == permit.lane)
	}
	return !r.benchmarkHeldLocked(s.Provider, model, lane)
}

func benchmarkPermit(ctx context.Context) *BenchmarkReservation {
	b, _ := ctx.Value(benchmarkGuardKey{}).(*BenchmarkReservation)
	return b
}

func (b *BenchmarkReservation) Current() bool {
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	s, err := b.r.active(b.s.Provider)
	return err == nil && s == b.s && s.benchmark == b
}

// The worker executes a queued drain by lane ID. A benchmark without a
// pinned lane must account for both the selected and the current model.
func (b *BenchmarkReservation) waitsForAction(s *session) bool {
	a := s.residency.action
	if a == nil {
		return false
	}
	if b.model == "*" || a.model == b.model || a.target == b.model || b.lane != "" && a.lane == b.lane {
		return true
	}
	if a.manualDrainModel == "" {
		return false
	}
	current, _ := s.residency.lane(a.lane)
	return a.manualDrainModel == b.model || current.Model == b.model
}

// WaitDrained waits for work admitted before acquisition, including a lane that
// temporarily vanishes from telemetry. Heartbeats also report engine-side requests.
func (b *BenchmarkReservation) WaitDrained(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		b.r.mu.Lock()
		s, err := b.r.active(b.s.Provider)
		if err != nil || s != b.s || s.benchmark != b {
			b.r.mu.Unlock()
			return ErrBenchmarkOwner
		}
		busy := len(s.residency.restarting) > 0 || s.bookedModels[b.model] > 0 || b.model == "*" && len(s.bookedModels) > 0
		for p := range s.pendingLoads {
			if b.model == "*" || p.model == b.model || b.lane != "" && p.lane == b.lane {
				busy = true
			}
		}
		if b.waitsForAction(s) {
			busy = true
		}
		for _, lane := range s.warm.lanes {
			if (b.model == "*" || lane.model == b.model) && (lane.running > 0 || lane.waiting > 0) {
				busy = true
				break
			}
		}
		if !busy {
			b.r.mu.Unlock()
			return nil
		}
		if b.r.warmChanged == nil {
			b.r.warmChanged = make(chan struct{})
		}
		changed := b.r.warmChanged
		b.r.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-tick.C:
		}
	}
}

// BoundCommand sends to the originally reserved socket even if an identically
// named replacement registers between validation and dispatch.
func (b *BenchmarkReservation) BoundCommand(ctx context.Context, action string, params map[string]any) (Frame, error) {
	return b.r.commandGuarded(ctx, b.s.Provider, action, params, b.s, func() bool { return b.s.benchmark == b && !b.s.calibrating && !b.r.cordonedLocked(b.s.Provider) })
}

func (b *BenchmarkReservation) Lane() string {
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	return b.lane
}
