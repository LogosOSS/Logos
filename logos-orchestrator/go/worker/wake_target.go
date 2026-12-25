package worker

import (
	"cmp"
	"encoding/json"
)

func wakeStateRank(state string) int {
	switch state {
	case "running":
		return 0
	case "loaded":
		return 1
	case "sleeping":
		return 2
	case "cold":
		return 3
	case "starting":
		return 4
	default:
		return 5
	}
}

func (l *coldLane) wakeTTFT() float64 {
	var hist telemetry
	if json.Unmarshal(l.Backend.TTFT, &hist) != nil {
		return 0
	}
	return num(p95Bucket(hist))
}

// Rank sleeping targets separately from fair turns among serving lanes.
// Only inspect latency histograms for otherwise equally busy candidates.
func compareWakeLane(a, b *coldLane) int {
	if order := cmp.Or(
		cmp.Compare(wakeStateRank(a.State), wakeStateRank(b.State)),
		cmp.Compare(signalNumber(a.Backend.Waiting), signalNumber(b.Backend.Waiting)),
		cmp.Compare(signalNumber(a.Backend.Running), signalNumber(b.Backend.Running)),
		cmp.Compare(signalNumber(a.Active), signalNumber(b.Active)),
	); order != 0 {
		return order
	}
	return cmp.Or(cmp.Compare(a.wakeTTFT(), b.wakeTTFT()), cmp.Compare(b.VRAM, a.VRAM), cmp.Compare(a.ID, b.ID))
}
