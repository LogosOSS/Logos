package worker

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"
)

const laneCountsProtocol = "logos-counts-v1"

// Each websocket reader owns its last full status. An occupancy report
// replaces every count, including zeroes. Pass it through the regular status
// path even if unchanged so reservations and forwarding budgets advance.
type laneUpdates struct {
	enabled     bool
	calibrating *bool
	base        map[string]json.RawMessage
	lanes       []countLane
	capacity    []byte
}

type countLane struct {
	id     string
	prefix []byte
}

var errLaneCounts = errors.New("lane counts do not match the current worker status")

func (u *laneUpdates) expand(f *Frame) error {
	switch f.Type {
	case "hello":
		*u = laneUpdates{enabled: u.enabled}
		return nil
	case "status":
		f.LaneCounts = nil
		if u.enabled {
			*u = laneUpdates{enabled: true, base: f.Runtime, calibrating: f.Calibrating}
		}
		return nil
	case "lane_counts":
		if !u.enabled || len(f.LaneCounts) == 0 || u.base == nil {
			return errLaneCounts
		}
	default:
		return nil
	}
	if u.lanes == nil {
		if err := u.prepare(); err != nil {
			return err
		}
	}
	if len(f.LaneCounts) != len(u.lanes) {
		return errLaneCounts
	}
	// Published snapshots may still be in use by the scheduler and store.
	lanes := make([]byte, 0, len(u.base["lanes"])+16*len(u.lanes))
	lanes = append(lanes, '[')
	total := 0
	for i, lane := range u.lanes {
		n := f.LaneCounts[lane.id]
		if n == nil || *n < 0 || *n > math.MaxInt-total {
			return errLaneCounts
		}
		total += *n
		if i > 0 {
			lanes = append(lanes, ',')
		}
		lanes = appendCount(lanes, lane.prefix, *n)
	}
	runtime := maps.Clone(u.base)
	runtime["lanes"] = append(lanes, ']')
	if u.capacity != nil {
		runtime["capacity"] = appendCount(nil, u.capacity, total)
	}
	*f = Frame{Type: "status", Runtime: runtime, Calibrating: u.calibrating, LaneCounts: f.LaneCounts}
	return nil
}

// Only occupancy can change between complete reports. Reuse parsed engine
// metrics, device readings and calibrated profiles under the registry lock.
func (s *session) observeStatus(counts map[string]*int, now time.Time) bool {
	if counts == nil || len(counts) != len(s.residency.rows) {
		s.warm.observe(s.Runtime)
		return s.residency.observe(s, now)
	}
	rows := slices.Clone(s.residency.rows)
	for i := range rows {
		n := counts[rows[i].ID]
		if n == nil {
			return s.observeStatus(nil, now)
		}
		rows[i].Active = strconv.AppendInt(nil, int64(*n), 10)
	}
	for i := range s.warm.lanes {
		lane := &s.warm.lanes[i]
		n := counts[lane.id]
		if n == nil {
			return s.observeStatus(nil, now)
		}
		lane.running = max(lane.engineRunning, float64(*n))
	}
	clear(s.warm.fresh)
	s.residency.rows = rows
	return s.residency.observeActivity(s, now)
}

func (u *laneUpdates) prepare() error {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(u.base["lanes"], &rows) != nil || len(rows) == 0 {
		return errLaneCounts
	}
	seen := make(map[string]bool, len(rows))
	lanes := make([]countLane, len(rows))
	for i, row := range rows {
		var id string
		if json.Unmarshal(row["lane_id"], &id) != nil || id == "" || seen[id] {
			return errLaneCounts
		}
		seen[id] = true
		lanes[i] = countLane{id: id, prefix: countPrefix(row)}
	}
	if data := u.base["capacity"]; data != nil {
		var capacity map[string]json.RawMessage
		if json.Unmarshal(data, &capacity) != nil || capacity == nil {
			return errLaneCounts
		}
		u.capacity = countPrefix(capacity)
	}
	u.lanes = lanes
	return nil
}

// Encode the immutable fields only once per full snapshot. The map contains
// only valid RawMessages decoded from the original object. Keep nested
// active_requests fields and arbitrary precision numbers intact.
func countPrefix(row map[string]json.RawMessage) []byte {
	delete(row, "active_requests")
	b, _ := json.Marshal(row)
	b = b[:len(b)-1] // drop the closing brace
	if len(b) > 1 {
		b = append(b, ',')
	}
	return append(b, `"active_requests":`...)
}

func appendCount(dst, prefix []byte, n int) []byte {
	dst = append(dst, prefix...)
	dst = strconv.AppendInt(dst, int64(n), 10)
	return append(dst, '}')
}
