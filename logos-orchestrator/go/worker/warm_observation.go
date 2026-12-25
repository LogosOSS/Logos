package worker

import (
	"cmp"
	"encoding/json"
	"math"
)

type warmLaneReport struct {
	laneTelemetry
	VRAM   float64 `json:"effective_vram_mb"`
	Loaded []struct {
		Name string `json:"name"`
	} `json:"loaded_models"`
}

// Immutable across status reports so each lease retains the serving worker's
// memory reading even if the worker reconnects before the request completes.
type vramSnapshot struct {
	measured bool
	freeMB   int32
	usedMB   int64
}

func observeVRAM(raw json.RawMessage, rows []warmLaneReport, lanesOK bool) *vramSnapshot {
	var devices struct {
		Telemetry bool    `json:"telemetry_available"`
		Nvidia    bool    `json:"nvidia_smi_available"`
		Free      float64 `json:"free_memory_mb"`
	}
	var err error
	if len(raw) != 0 {
		err = json.Unmarshal(raw, &devices)
	}
	if devices.Telemetry || devices.Nvidia {
		if err != nil || devices.Free < 0 || devices.Free >= math.MaxInt32+1 {
			return nil
		}
		return &vramSnapshot{measured: true, freeMB: int32(devices.Free)}
	}
	if !lanesOK {
		return nil
	}
	return residentVRAM(rows)
}

// In the absence of hardware telemetry the last lane reporting each
// resident model supplies its footprint. Keep bytes until after summing.
func residentVRAM(rows []warmLaneReport) *vramSnapshot {
	const mib = 1 << 20
	loaded := make(map[string]int64)
	for _, row := range rows {
		for _, model := range row.Loaded {
			name := cmp.Or(model.Name, row.Model)
			if name == "" {
				continue
			}
			if row.VRAM < 0 || row.VRAM >= math.MaxInt32+1 {
				return nil
			}
			loaded[name] = int64(row.VRAM * mib)
		}
	}
	var used int64
	for _, size := range loaded {
		used = min(used+size, math.MaxInt32*mib)
	}
	return &vramSnapshot{usedMB: used / mib}
}

// AvailableVRAMMB returns free MiB at dispatch. A reported zero overrides
// the configured capacity. Invalid readings leave the log column NULL.
func (l *WarmLease) AvailableVRAMMB(configuredMB int64) *int32 {
	var free int32
	switch {
	case l.vram == nil:
		return nil
	case l.vram.measured:
		free = l.vram.freeMB
	case configuredMB > math.MaxInt32:
		return nil
	case configuredMB > l.vram.usedMB:
		free = int32(configuredMB - l.vram.usedMB)
	}
	return &free
}
