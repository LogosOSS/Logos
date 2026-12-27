package worker

// Only a passive demand drain can coexist with a queued wake. The
// draining lane and every possible target must use known, separate GPUs.
// A cold load has no fixed placement, so it remains exclusive.
func (s *session) allowsPlacement(p *coldProposal) bool {
	state := &s.residency
	if !state.mutating() {
		return true
	}
	a := state.action
	if !state.waitingForIdle || a == nil || len(state.restarting) > 0 || !s.independentWake(a.lane, p) {
		return false
	}
	victim, ok := state.lane(a.lane)
	if !ok || !state.committedDrain(victim, a.target) || !busyLane(s, victim) {
		return false
	}
	wake, _ := state.lane(p.lane)
	found := false
	for _, l := range state.rows {
		if l.Model != a.target {
			continue
		}
		if l.Sleep != "sleeping" || !disjointGPUs(l, wake) {
			return false
		}
		found = true
	}
	return found
}
