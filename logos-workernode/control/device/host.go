package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The simulator build points this at its virtual Linux memory sensor.
var memInfoPath = "/proc/meminfo"

func HostMemory() map[string]any {
	m := map[string]any{"timestamp": time.Now().UTC(), "source": "unavailable", "total_mb": 0, "available_mb": 0, "used_mb": 0, "swap_total_mb": 0, "swap_used_mb": 0}
	raw, err := os.ReadFile(memInfoPath)
	if err != nil {
		return m
	}
	values := map[string]float64{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseFloat(fields[1], 64)
		if err == nil {
			values[strings.TrimSuffix(fields[0], ":")] = v / 1024
		}
	}
	total := values["MemTotal"]
	if total <= 0 {
		return m
	}
	available, ok := values["MemAvailable"]
	if !ok {
		available = values["MemFree"] + values["Buffers"] + values["Cached"]
	}
	m["source"] = "proc-meminfo"
	m["total_mb"] = total
	m["available_mb"] = available
	m["used_mb"] = max(0, total-available)
	m["swap_total_mb"] = values["SwapTotal"]
	m["swap_used_mb"] = max(0, values["SwapTotal"]-values["SwapFree"])
	return m
}
func Disk(path string) map[string]any {
	out := map[string]any{"timestamp": time.Now().UTC(), "source": "unavailable", "path": path, "total_mb": 0, "used_mb": 0, "free_mb": 0}
	for path != "" {
		var st syscall.Statfs_t
		if syscall.Statfs(path, &st) == nil {
			mb := float64(st.Bsize) / (1024 * 1024)
			out["source"] = "statvfs"
			out["total_mb"] = float64(st.Blocks) * mb
			out["free_mb"] = float64(st.Bavail) * mb
			out["used_mb"] = float64(st.Blocks-st.Bfree) * mb
			return out
		}
		next := filepath.Dir(path)
		if next == path {
			break
		}
		path = next
	}
	return out
}
func GPUHealth(ctx context.Context) (string, string) {
	b, err := exec.LookPath(NvidiaPath())
	if err != nil {
		return "ok", "nvidia-smi absent"
	}
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(c, b, "--query-gpu=index,memory.total,memory.used,memory.free,power.draw,fan.speed,temperature.gpu", "--format=csv,noheader,nounits").Output()
	if err != nil {
		if c.Err() != nil {
			return "gpu-query-timeout", "nvidia-smi timed out"
		}
		return "gpu-query-failed", err.Error()
	}
	return healthCSV(string(raw))
}
func healthCSV(raw string) (string, string) {
	fields := []string{"total", "used", "free", "power", "fan", "temp"}
	degraded := "gpu-na"
	var messages []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		parts := strings.Split(line, ",")
		if len(parts) < 7 {
			continue
		}
		for i, k := range fields {
			value := strings.TrimSpace(parts[i+1])
			wedge := slices.Contains([]string{"[Error]", "ERR!", "[ERR!]", "Unknown Error", "[Unknown Error]"}, value)
			if wedge || i < 3 && strings.ToUpper(value) == "N/A" {
				if wedge {
					degraded = "gpu-error"
				}
				messages = append(messages, fmt.Sprintf("GPU%s.%s=%s", strings.TrimSpace(parts[0]), k, value))
			}
		}
	}
	if len(messages) > 0 {
		return degraded, strings.Join(messages[:min(len(messages), 10)], ", ")
	}
	return "ok", ""
}
func healthStorage() (string, string) {
	for _, p := range []string{"/usr/share/logos/models/.hf_cache/hub", "/usr/share/logos/models/.hf_cache", os.Getenv("HF_HOME"), os.Getenv("HF_HUB_CACHE")} {
		if p == "" {
			continue
		}
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			_, err = f.Readdirnames(1)
			f.Close()
		}
		if errors.Is(err, syscall.EIO) {
			return "filesystem-eio", p
		}
		if errors.Is(err, syscall.EROFS) {
			return "filesystem-readonly", p
		}
		return "ok", ""
	}
	return "ok", "no HF cache path configured"
}
func Health(ctx context.Context) map[string]any {
	return hostHealth(GPUHealth(ctx))
}
func hostHealth(gs, gd string) map[string]any {
	ss, sd := healthStorage()
	out := map[string]any{"healthy": gs == "ok" && ss == "ok", "checked_at": time.Now().UTC(), "sensors": map[string]any{"gpu": map[string]string{"state": gs, "detail": gd}, "storage": map[string]string{"state": ss, "detail": sd}}, "reason_code": nil, "reason_detail": nil}
	if gs != "ok" {
		out["reason_code"], out["reason_detail"] = gs, gd
	} else if ss != "ok" {
		out["reason_code"], out["reason_detail"] = ss, sd
	}
	return out
}

// A live health query also supplies the periodic placement inventory. Older
// drivers that cannot return all fields still use the narrower health query.
func (s *Sampler) LiveHealth() LiveHealth {
	return LiveHealth{probe: func(ctx context.Context) map[string]any {
		if s.binary == "" || s.query == nil {
			return hostHealth("ok", "nvidia-smi absent")
		}
		started := time.Now()
		const fields = "index,uuid,name,memory.used,memory.total,utilization.gpu,temperature.gpu,power.draw,compute_cap,memory.free,fan.speed"
		out, err := exec.CommandContext(ctx, s.binary, "--query-gpu="+fields, "--format=csv,noheader,nounits").Output()
		if err != nil {
			return Health(ctx)
		}
		var health strings.Builder
		for line := range strings.SplitSeq(string(out), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			v := strings.Split(line, ",")
			if len(v) != 11 {
				return Health(ctx)
			}
			health.WriteString(strings.Join([]string{v[0], v[4], v[3], v[9], v[7], v[10], v[6]}, ","))
			health.WriteByte('\n')
		}
		s.applySample(started, ParseNvidia(string(out)))
		return hostHealth(healthCSV(health.String()))
	}}
}
