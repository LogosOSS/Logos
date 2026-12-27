// Package device samples NVIDIA telemetry used by worker status and lane placement.
package device

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Info struct {
	ID           string   `json:"device_id"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	Used         float64  `json:"memory_used_mb"`
	Total        float64  `json:"memory_total_mb"`
	Free         float64  `json:"memory_free_mb"`
	Utilization  *float64 `json:"utilization_percent"`
	Temperature  *float64 `json:"temperature_celsius"`
	Power        *float64 `json:"power_draw_watts"`
	Health       string   `json:"health"`
	HealthReason string   `json:"health_reason"`
	Extra        struct {
		Index             int     `json:"index"`
		ComputeCapability *string `json:"compute_capability"`
	} `json:"extra"`
}

type Summary struct {
	Timestamp          time.Time `json:"timestamp"`
	Mode               string    `json:"mode"`
	NvidiaAvailable    bool      `json:"nvidia_smi_available"`
	TelemetryAvailable bool      `json:"telemetry_available"`
	Degraded           string    `json:"degraded_reason"`
	Faults             []string  `json:"gpu_faults"`
	Faulted            []int     `json:"faulted_gpu_indices"`
	Devices            []Info    `json:"devices"`
	Total              float64   `json:"total_memory_mb"`
	Used               float64   `json:"used_memory_mb"`
	Free               float64   `json:"free_memory_mb"`
}

func empty(available bool) Summary {
	return Summary{Mode: "none", Timestamp: time.Now().UTC(), NvidiaAvailable: available, TelemetryAvailable: available, Devices: []Info{}, Faults: []string{}, Faulted: []int{}}
}

func reading(value string) *float64 {
	v, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

func faultMarker(fields []string) string {
	for _, field := range fields {
		for _, name := range []string{"GPU requires reset", "GPU is lost", "Unknown Error"} {
			if strings.Contains(field, name) {
				return name
			}
		}
	}
	return ""
}

// ParseNvidia converts the unitless, headerless CSV emitted by nvidia-smi.
// Failed GPUs still appear in the fault list if their memory is unreadable.
func ParseNvidia(raw string) Summary {
	s := empty(true)
	var reasons []string
	for line := range strings.SplitSeq(raw, "\n") {
		parts := strings.Split(line, ",")
		if len(parts) < 8 {
			continue
		}
		for i, p := range parts {
			parts[i] = strings.TrimSpace(p)
		}
		index, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		d := Info{ID: parts[1], Name: parts[2], Kind: "nvidia", Health: "ok"}
		if d.ID == "" {
			d.ID = parts[0]
		}
		d.Extra.Index = index
		if len(parts) > 8 {
			d.Extra.ComputeCapability = &parts[8]
		}
		used, total := reading(parts[3]), reading(parts[4])
		fault := faultMarker(parts[3:8])
		if fault != "" {
			d.Health, d.HealthReason = "faulted", fault
			s.Faults = append(s.Faults, fmt.Sprintf("gpu%d (%s): %s", index, d.ID, fault))
			s.Faulted = append(s.Faulted, index)
			reasons = append(reasons, fmt.Sprintf("gpu%d: faulted (%s)", index, fault))
		}
		if used == nil || total == nil {
			if fault == "" {
				reasons = append(reasons, fmt.Sprintf("gpu%d: invalid memory telemetry", index))
			}
			continue
		}
		d.Used, d.Total, d.Free = *used, *total, max(*total-*used, 0)
		d.Utilization, d.Temperature, d.Power = reading(parts[5]), reading(parts[6]), reading(parts[7])
		if fault == "" {
			var partial []string
			if d.Utilization == nil {
				partial = append(partial, "utilization")
			}
			if d.Temperature == nil {
				partial = append(partial, "temperature")
			}
			if parts[7] != "[N/A]" && d.Power == nil {
				partial = append(partial, "power")
			}
			if len(partial) > 0 {
				d.Health = "degraded"
				d.HealthReason = "missing " + strings.Join(partial, ", ")
				reasons = append(reasons, fmt.Sprintf("gpu%d: %s", index, d.HealthReason))
			}
		}
		s.Devices = append(s.Devices, d)
		s.Total += d.Total
		s.Used += d.Used
		s.Free += d.Free
	}
	s.Degraded = strings.Join(reasons[:min(3, len(reasons))], "; ")
	if len(s.Devices) > 0 {
		s.Mode = "nvidia"
	}
	return s
}

type Sampler struct {
	binary      string
	mutex       sync.RWMutex
	lastStarted time.Time
	summary     Summary
	query       func(context.Context) (string, error)
}

// NvidiaPath identifies the driver utility mounted by the NVIDIA container runtime.
func NvidiaPath() string {
	if st, err := os.Stat("/usr/bin/nvidia-smi"); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 {
		return "/usr/bin/nvidia-smi"
	}
	return "/usr/local/nvidia/bin/nvidia-smi"
}

func NewNvidia() *Sampler { return NewNvidiaAt(NvidiaPath()) }
func NewNvidiaAt(binary string) *Sampler {
	if !filepath.IsAbs(binary) {
		binary = ""
	}
	_, err := exec.LookPath(binary)
	s := &Sampler{binary: binary, summary: empty(err == nil)}
	if err != nil {
		s.summary.Degraded = "nvidia-smi not found"
		return s
	}
	s.query = func(ctx context.Context) (string, error) {
		const fields = "index,uuid,name,memory.used,memory.total,utilization.gpu,temperature.gpu,power.draw"
		for _, query := range []string{fields + ",compute_cap", fields} {
			deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
			output, err := exec.CommandContext(deadline, binary, "--query-gpu="+query, "--format=csv,noheader,nounits").Output()
			canceled := deadline.Err()
			cancel()
			if canceled != nil {
				return "", canceled
			}
			if err == nil {
				return string(output), nil
			}
			if query == fields {
				return "", err
			}
		}
		return "", fmt.Errorf("no NVIDIA query configured")
	}
	return s
}

func (s *Sampler) Poll(ctx context.Context) bool {
	if s.query == nil {
		return false
	}
	started := time.Now()
	raw, err := s.query(ctx)
	if err != nil {
		return false
	}
	return s.applySample(started, ParseNvidia(raw))
}
func (s *Sampler) applySample(started time.Time, next Summary) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	// A forced post-wake refresh can overtake a scheduled poll.
	if !started.Before(s.lastStarted) {
		s.lastStarted = started
		s.summary = next
	}
	return len(s.summary.Devices) > 0
}

// Snapshot returns the latest completed sample. Callers must treat the slices as read-only.
func (s *Sampler) Snapshot() Summary {
	s.mutex.RLock()
	v := s.summary
	s.mutex.RUnlock()
	v.Timestamp = time.Now().UTC()
	return v
}

func (s *Sampler) Run(ctx context.Context, interval time.Duration) {
	if s.query == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mutex.RLock()
			due := time.Since(s.lastStarted) >= interval
			s.mutex.RUnlock()
			if due {
				s.Poll(ctx)
			}
		}
	}
}

// CUDAArch returns the capability list understood by torch's extension compiler.
func (s Summary) CUDAArch() string {
	var caps []string
	for _, d := range s.Devices {
		if d.Extra.ComputeCapability == nil {
			continue
		}
		c := *d.Extra.ComputeCapability
		if !slices.Contains(caps, c) {
			caps = append(caps, c)
		}
	}
	slices.Sort(caps)
	return strings.Join(caps, ";")
}
