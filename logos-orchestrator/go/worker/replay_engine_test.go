package worker

import (
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type replayJob struct {
	request        *replayRequest
	prompt, output int
	serviceFirst   float64
	first, ready   time.Time
	remaining      float64
	done           chan struct{}
}

func (j *replayJob) prefix() float64 { return float64(j.prompt+j.output) - j.remaining }

// The replay driver holds its lock for every call. Only timer callbacks
// acquire it here. Each engine represents one continuous batch on one lane.
type replayEngine struct {
	profile        *replayProfile
	lock, unlock   func()
	active, parked []*replayJob
	last           time.Time
	prefillUntil   time.Time
	timer          *time.Timer
	revision       uint64
}

func (e *replayEngine) counts() (running, waiting int) { return len(e.active), len(e.parked) }

func (e *replayEngine) usage() float64 {
	var tokens float64
	for _, j := range e.active {
		tokens += j.prefix()
	}
	return tokens
}

func (e *replayEngine) step() float64 {
	switch n := len(e.active); {
	case n <= 1:
		return e.profile.Decode[0]
	case n <= 4:
		return e.profile.Decode[1]
	case n <= 16:
		return e.profile.Decode[2]
	default:
		return e.profile.Decode[3]
	}
}

// Integrate only the part of each stream past prefill at the old batch rate.
func (e *replayEngine) advance() {
	now := time.Now()
	step := e.step()
	for _, j := range e.active {
		elapsed := min(now.Sub(e.last), now.Sub(j.ready))
		if elapsed > 0 {
			j.remaining = max(0, j.remaining-elapsed.Seconds()/step)
		}
	}
	e.last = now
}

func replaySeconds(s float64) time.Duration {
	return time.Duration(math.Round(s * float64(time.Second)))
}

// Engine sequence limits can be lower than the registry's booking limit.
func (e *replayEngine) full() bool {
	if e.profile.MaxSequences > 0 && len(e.active) >= e.profile.MaxSequences {
		return true
	}
	if e.profile.TP == 2 {
		return len(e.active) >= 99
	}
	return len(e.active) >= 200
}

func (e *replayEngine) add(j *replayJob) {
	e.advance()
	// Prefill emits the first token. The remaining tokens share the decode rate.
	j.remaining = float64(j.output - 1)
	if e.full() || len(e.parked) > 0 || len(e.active) > 0 && e.usage()+j.prefix() > float64(e.profile.KV) {
		// A stale status can admit work before the worker reports its queue.
		j.first = e.last.Add(math.MaxInt64)
		e.parked = append(e.parked, j)
		return
	}
	j.first = e.initialPrefill(j)
	j.ready = j.first
	e.active = append(e.active, j)
	e.schedule()
}

// The optional client-time draw applies only to initial admission. Rebuilding
// a preempted prefix still uses the engine's token rate.
func (e *replayEngine) initialPrefill(j *replayJob) time.Time {
	if req := j.request; req != nil && len(req.Potential) == 4 {
		req.Group = min(2, len(e.active))
		if slices.ContainsFunc(e.active, func(a *replayJob) bool { return a.first.After(e.last) }) {
			req.Group = 3
		}
		req.ServiceActual = req.Potential[req.Group]
		return e.prefillSeconds(req.ServiceActual)
	}
	if j.serviceFirst > 0 {
		return e.prefillSeconds(j.serviceFirst)
	}
	return e.prefill(float64(j.prompt))
}

func (e *replayEngine) prefill(tokens float64) time.Time {
	return e.prefillSeconds(tokens / e.profile.Prefill)
}

// A sensitivity run gives concurrent prompts a single FIFO prefill server.
// The historical service model lets them prefill concurrently. An interrupted
// prefill retains its reservation, so this is deliberately conservative.
func (e *replayEngine) prefillSeconds(seconds float64) time.Time {
	start := e.last
	if e.profile.Serial && e.prefillUntil.After(start) {
		start = e.prefillUntil
	}
	e.prefillUntil = start.Add(replaySeconds(seconds))
	return e.prefillUntil
}

// A timed-out job releases its prefix without producing a completion event.
func (e *replayEngine) remove(j *replayJob) {
	e.advance()
	if i := slices.Index(e.active, j); i >= 0 {
		e.active = slices.Delete(e.active, i, i+1)
	} else if i := slices.Index(e.parked, j); i >= 0 {
		e.parked = slices.Delete(e.parked, i, i+1)
	} else {
		return
	}
	e.resume()
	e.schedule()
}

func (e *replayEngine) resume() {
	for len(e.parked) > 0 && !e.full() {
		j := e.parked[0]
		if len(e.active) > 0 && e.usage()+j.prefix() > .9*float64(e.profile.KV) {
			return
		}
		// Preemption invalidates the KV cache. Rebuild the generated prefix
		// before continuing, preserving any first token already delivered.
		if j.ready.IsZero() {
			j.ready = e.initialPrefill(j)
		} else {
			j.ready = e.prefill(j.prefix())
		}
		if j.first.After(j.ready) {
			j.first = j.ready
		}
		e.active = append(e.active, j)
		e.parked = e.parked[1:]
	}
}

func (e *replayEngine) preempt() {
	last := len(e.active) - 1
	victim := e.active[last]
	e.active = e.active[:last]
	if victim.first.After(e.last) {
		// No first token can be observed until this stream resumes.
		victim.first = e.last.Add(math.MaxInt64)
	}
	e.parked = slices.Insert(e.parked, 0, victim)
}

func (e *replayEngine) schedule() {
	e.revision++
	if e.timer != nil {
		e.timer.Stop()
	}
	n := len(e.active)
	if n == 0 {
		return
	}
	step := e.step()
	due, earliest := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for _, j := range e.active {
		delay := max(0, j.ready.Sub(e.last))
		earliest = min(earliest, delay)
		due = min(due, delay+replaySeconds(step*j.remaining))
	}
	// Bound the next step by free KV capacity. While streams are prefilling
	// this bound can fire early, in which case we recalculate without eviction.
	room := float64(e.profile.KV) - e.usage()
	if n > 1 && room <= 1e-5 && due > time.Nanosecond {
		e.preempt()
		e.schedule()
		return
	}
	pressure := earliest + max(time.Nanosecond, replaySeconds(room*step/float64(n)))
	checkPressure := n > 1 && pressure+time.Nanosecond < due
	if checkPressure {
		due = pressure
	}
	revision := e.revision
	e.timer = time.AfterFunc(due, func() {
		e.lock()
		defer e.unlock()
		// A timer already fired when a new job joined can still be waiting
		// on the driver lock after its batch has changed.
		if revision != e.revision {
			return
		}
		e.advance()
		if checkPressure {
			if e.usage() >= float64(e.profile.KV)-1e-5 {
				e.preempt()
			}
		} else {
			e.active = slices.DeleteFunc(e.active, func(j *replayJob) bool {
				if j.remaining >= 1e-6 || j.ready.After(e.last) {
					return false
				}
				close(j.done)
				return true
			})
			e.resume()
		}
		e.schedule()
	})
}

func TestReplayBatchRateChangesAtAdmissionAndCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &replayProfile{KV: 100, Prefill: 10, Decode: [4]float64{1, 2, 3, 4}}
		var mu sync.Mutex
		e := replayEngine{profile: p, lock: mu.Lock, unlock: mu.Unlock}
		start := time.Now()
		a := &replayJob{prompt: 10, output: 5, done: make(chan struct{})}
		b := &replayJob{prompt: 10, output: 2, done: make(chan struct{})}
		mu.Lock()
		e.add(a)
		mu.Unlock()
		time.Sleep(2 * time.Second)
		mu.Lock()
		e.add(b)
		mu.Unlock()
		<-b.done
		mu.Lock()
		remaining := a.remaining
		mu.Unlock()
		if time.Since(start) != 5*time.Second || b.first.Sub(start) != 3*time.Second || remaining != 1.5 {
			t.Fatalf("time %v, first %v, remaining %v", time.Since(start), b.first.Sub(start), remaining)
		}
		<-a.done
		synctest.Wait()
		if time.Since(start) != 6500*time.Millisecond || e.usage() != 0 {
			t.Fatal("single-stream rate was not restored")
		}
	})
}

func TestReplayKVPreemptionAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &replayProfile{KV: 11, Prefill: 4, Decode: [4]float64{1, 1, 1, 1}}
		var mu sync.Mutex
		e := replayEngine{profile: p, lock: mu.Lock, unlock: mu.Unlock}
		start := time.Now()
		a := &replayJob{prompt: 4, output: 5, done: make(chan struct{})}
		b := &replayJob{prompt: 4, output: 5, done: make(chan struct{})}
		mu.Lock()
		e.add(a)
		e.add(b)
		mu.Unlock()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		mu.Lock()
		running, waiting := e.counts()
		parked := running == 1 && waiting == 1 && e.parked[0] == b
		mu.Unlock()
		if !parked {
			t.Fatal("youngest stream was not parked")
		}
		<-b.done
		synctest.Wait()
		// Resume at 5s, recompute 5.5 tokens at 4 tokens/s, then decode 3.5.
		if time.Since(start) != 9875*time.Millisecond || b.first.Sub(start) != time.Second {
			t.Fatalf("completion %v, first %v", time.Since(start), b.first.Sub(start))
		}
		c := &replayJob{prompt: 4, output: 5, done: make(chan struct{})}
		d := &replayJob{prompt: 5, output: 2, done: make(chan struct{})}
		mu.Lock()
		e.add(c)
		e.add(d)
		mu.Unlock()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		mu.Lock()
		e.remove(d)
		mu.Unlock()
		if !d.first.After(time.Now()) {
			t.Fatal("preempted prefill produced a first token")
		}
		<-c.done
		synctest.Wait()
		select {
		case <-d.done:
			t.Fatal("timed-out job completed")
		default:
		}
	})
}

func TestReplayPrefillContention(t *testing.T) {
	for _, serial := range []bool{false, true} {
		start := time.Unix(0, 0)
		e := replayEngine{last: start, profile: &replayProfile{Serial: serial, Prefill: 20}}
		a, b := e.prefill(20), e.prefill(10)
		want := 500 * time.Millisecond
		if serial {
			want += time.Second
		}
		if a.Sub(start) != time.Second || b.Sub(start) != want {
			t.Fatal(serial, a, b)
		}
	}
}

func TestReplayServiceAfterWaitingForSequenceSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &replayProfile{KV: 100, Prefill: 10, MaxSequences: 1, Decode: [4]float64{1}}
		var mu sync.Mutex
		e := replayEngine{profile: p, lock: mu.Lock, unlock: mu.Unlock}
		start := time.Now()
		a := &replayJob{prompt: 10, output: 2, serviceFirst: .5, done: make(chan struct{})}
		b := &replayJob{prompt: 10, output: 1, serviceFirst: .25, done: make(chan struct{})}
		mu.Lock()
		e.add(a)
		e.add(b)
		mu.Unlock()
		<-b.done
		if a.first.Sub(start) != 500*time.Millisecond || b.first.Sub(start) != 1750*time.Millisecond {
			t.Fatal("first token must include the wait for the preceding stream")
		}
	})
}
