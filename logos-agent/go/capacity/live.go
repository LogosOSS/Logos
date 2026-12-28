package capacity

import (
	"encoding/json"
	"strings"
	"time"
)

type liveSet struct {
	known                 bool
	headroom              int
	samples, observations map[Marker]bool
}
type engine struct {
	State   string          `json:"runtime_state"`
	Running json.RawMessage `json:"requests_running"`
	Waiting json.RawMessage `json:"queue_waiting"`
}

func fresh(runtime runtimeState, now time.Time, maxAge time.Duration) (string, bool) {
	if !runtime.Online || runtime.Cordoned || runtime.Session == "" {
		return "", false
	}
	var raw string
	if json.Unmarshal(runtime.Observed, &raw) != nil {
		return "", false
	}
	stamp, err := time.Parse(time.RFC3339Nano, strings.Replace(raw, " ", "T", 1))
	if err != nil {
		return "", false
	}
	age := now.Sub(stamp)
	return raw, age >= -maxAge && age <= maxAge
}
func normalize(entries []entry, opts Options) ([]entry, liveSet) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	s := liveSet{samples: map[Marker]bool{}, observations: map[Marker]bool{}}
	headroom := map[string]int{}
	required := map[string]bool{}
	clearModel := map[string]bool{}
	normalized := make([]entry, 0, len(entries))
	for _, e := range entries {
		if opts.Lane != nil && !opts.Lane[e.pair] {
			continue
		}
		m := e.model
		if m.Loaded {
			required[e.name] = true
		}
		e.running, e.waiting, e.slots, e.resident = 0, 0, 0, false
		normalized = append(normalized, e)
		n := &normalized[len(normalized)-1]
		observed, ok := fresh(e.runtime, now, opts.MaxAge)
		if !ok {
			continue
		}
		var engines []engine
		if json.Unmarshal(m.Engines, &engines) != nil {
			continue
		}
		var ready, usable, running, waiting int
		clear := false
		for _, lane := range engines {
			if lane.State != "loaded" && lane.State != "running" {
				continue
			}
			ready++
			r, rok := count(lane.Running)
			w, wok := count(lane.Waiting)
			if !rok || !wok {
				continue
			}
			running += r
			waiting += w
			usable++
			if w == 0 && !m.Reserved {
				clear = true
			}
		}
		if usable == 0 {
			continue
		}
		available := 0
		if clear {
			clearModel[e.name] = true
			if m.Admission.Can {
				var ok bool
				available, ok = count(m.Admission.Limit)
				if !ok {
					available = 1
				}
			}
		}
		headroom[e.name] += available
		marker := Marker{e.pair.Provider, e.runtime.Session, observed}
		s.observations[marker] = true
		if available > 0 {
			s.samples[marker] = true
		}
		accepted := max(0, int(m.Active))
		n.slots = max(running, accepted) + available
		n.resident = true
		if b, ok := count(m.BenchmarkActive); m.Reserved && usable == ready && accepted == running+waiting && ok && b <= accepted {
			waiting -= max(0, b-running)
		}
		n.running, n.waiting = running, waiting
	}
	for i := range normalized {
		if clearModel[normalized[i].name] {
			normalized[i].waiting = 0
		}
	}
	s.known = len(headroom) > 0
	first := true
	for _, n := range headroom {
		if first || n < s.headroom {
			s.headroom = n
			first = false
		}
	}
	for name := range required {
		if _, present := headroom[name]; !present {
			s.known = false
		}
	}
	return normalized, s
}
