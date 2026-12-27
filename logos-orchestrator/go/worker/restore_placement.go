package worker

import (
	"maps"
	"slices"
)

type restorePin struct {
	model string
	gpus  []int
	tp    int
}

func (p restorePin) equal(other restorePin) bool {
	return p.model == other.model && p.tp == other.tp && (p.gpus == nil) == (other.gpus == nil) && slices.Equal(p.gpus, other.gpus)
}

func (s *session) requestRestore() {
	select {
	case s.restoreWake <- struct{}{}:
	default:
	}
}

// A reconnect reports empty GPUs before the first lock read. Reserve every
// missing lane from the same snapshot used to dispatch the first restore.
// The reservations survive the gap between commands and failed-load cooldowns.
func (s *session) acceptRestoreSnapshot(snapshot *lockSnapshot) bool {
	changed := s.restorePending
	s.restorePending = false
	for lane, update := range snapshot.revisions {
		if s.lockUpdates[lane] != update {
			s.mergeLock(lane, update)
			changed = true
		}
	}
	for _, lock := range snapshot.held {
		if s.lockUpdates[lock.id] != (lockRevision{lock.revision, true}) {
			continue
		}
		pins := lock.reservations()
		if !maps.EqualFunc(s.restorePins[lock.id], pins, restorePin.equal) {
			changed = true
			if s.restorePins == nil {
				s.restorePins = make(map[string]map[string]restorePin)
			}
			s.restorePins[lock.id] = pins
		}
	}
	if changed {
		s.coldCache = coldCache{}
	}
	return changed
}

func (lock restoreLock) reservations() map[string]restorePin {
	pins := make(map[string]restorePin, len(lock.record))
	for id, entry := range lock.record {
		model := recordedModel(entry)
		if isUnloading(entry) || model == "" {
			continue
		}
		config, _ := entry["lane_config"].(map[string]any)
		job := restoreWork{config: config}
		pins[id] = restorePin{model: model, gpus: restoreIDs(entry), tp: job.restoreTP()}
	}
	return pins
}

// Filter only a private placement snapshot. The reporting path still needs
// the real GPU inventory, and a restored lane can share its unused capacity.
func (s *session) excludeRestoreGPUs(d *coldDevices) {
	if s.restorePending {
		d.Devices = nil
		d.Free = 0
		return
	}
	for _, pins := range s.restorePins {
		for id, pin := range pins {
			if _, present := s.residency.lane(id); present {
				continue
			}
			d.reserveRestore(id, pin.gpus, s.residency.profiles[pin.model].hostFootprint(pin.model, s.residency.rows, pin.tp, false))
		}
	}
}

// A worker lock and a lane lock can reference the same saved lane. Reserve
// its name, slot and RAM once, and protect all GPUs named by either record.
func (d *coldDevices) reserveRestore(id string, ids []int, host float64) {
	if d.restoring == nil {
		d.restoring = make(map[string]float64)
	}
	d.restoring[id] = max(d.restoring[id], host)
	for i := range d.Devices {
		gpu := &d.Devices[i]
		if ids == nil || slices.Contains(ids, gpu.Extra.Index) {
			d.Free = max(0, d.Free-gpu.Free)
			gpu.Free = 0
			gpu.Health = "reserved"
		}
	}
}

func (d coldDevices) restoreHostMB() float64 {
	var total float64
	for _, mb := range d.restoring {
		total += mb
	}
	return total
}

func (d coldDevices) withRestoreSlots(rows []coldLane) []coldLane {
	rows = slices.Clip(rows)
	for id := range d.restoring {
		rows = append(rows, coldLane{laneTelemetry: laneTelemetry{ID: id}})
	}
	return rows
}
