package device

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type ComputeProcess struct {
	UUID   string
	PID    int
	Memory float64
}

// ComputeProcesses never treats a failed driver query as an idle device.
func ComputeProcesses(ctx context.Context) ([]ComputeProcess, error) {
	return computeProcessesAt(ctx, NvidiaPath())
}
func computeProcessesAt(ctx context.Context, binary string) ([]ComputeProcess, error) {
	if !filepath.IsAbs(binary) {
		return nil, errors.New("GPU driver executable needs an absolute path")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, binary, "--query-compute-apps=gpu_uuid,pid,used_memory", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, err
	}
	result := []ComputeProcess{}
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "No running processes found" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) != 3 || strings.TrimSpace(f[0]) == "" {
			return nil, errors.New("invalid GPU process telemetry")
		}
		pid, err := strconv.Atoi(strings.TrimSpace(f[1]))
		if err != nil || pid <= 0 {
			return nil, errors.New("invalid GPU process PID")
		}
		mb, err := strconv.ParseFloat(strings.TrimSpace(f[2]), 64)
		if err != nil || math.IsNaN(mb) || math.IsInf(mb, 0) || mb < 0 {
			return nil, errors.New("invalid GPU process memory")
		}
		result = append(result, ComputeProcess{strings.TrimSpace(f[0]), pid, mb})
	}
	return result, nil
}

// ProcessTree captures tensor-parallel worker PIDs before their engine leader exits.
func ProcessTree(root int) map[int]bool {
	owned := tree("/proc", root)
	owned[root] = true
	return owned
}
func tree(dir string, root int) map[int]bool {
	seen := map[int]bool{}
	if _, err := os.Stat(filepath.Join(dir, strconv.Itoa(root))); err != nil {
		return seen
	}
	queue := []int{root}
	for len(queue) > 0 && len(seen) < 256 {
		pid := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		children, _ := filepath.Glob(filepath.Join(dir, strconv.Itoa(pid), "task", "*", "children"))
		for _, file := range children {
			b, _ := os.ReadFile(file)
			for _, child := range strings.Fields(string(b)) {
				n, err := strconv.Atoi(child)
				if err == nil && n > 0 && !seen[n] {
					queue = append(queue, n)
				}
			}
		}
	}
	return seen
}
func memoryKB(dir string, pid int, file, key string) float64 {
	b, _ := os.ReadFile(filepath.Join(dir, strconv.Itoa(pid), file))
	for line := range strings.SplitSeq(string(b), "\n") {
		if !strings.HasPrefix(line, key+":") {
			continue
		}
		f := strings.Fields(line)
		if len(f) >= 3 && f[2] == "kB" {
			v, _ := strconv.ParseFloat(f[1], 64)
			return v
		}
	}
	return 0
}

type ProcessUsage struct {
	VRAM     map[string]float64
	Occupied map[string]bool
	Host     float64
	Source   string
}

func ProcessMemory(root int, processes []ComputeProcess) ProcessUsage {
	return processMemory("/proc", root, processes)
}
func processMemory(dir string, root int, processes []ComputeProcess) ProcessUsage {
	out := ProcessUsage{VRAM: map[string]float64{}, Occupied: map[string]bool{}, Source: "unknown"}
	owned := tree(dir, root)
	for _, p := range processes {
		if p.PID == os.Getpid() {
			continue
		}
		if owned[p.PID] {
			out.VRAM[p.UUID] += p.Memory
		} else {
			out.Occupied[p.UUID] = true
		}
	}
	var pss, rss float64
	for pid := range owned {
		pss += memoryKB(dir, pid, "smaps_rollup", "Pss")
		rss += memoryKB(dir, pid, "status", "VmRSS")
	}
	if pss > 0 {
		out.Host, out.Source = pss/1024, "pss"
	} else if rss > 0 {
		out.Host, out.Source = rss/1024, "rss"
	}
	return out
}

// WaitReleased checks both the engine and its TP workers. Driver errors have the
// same meaning as on older workers: only a confirmed lingering allocation is stuck.
func WaitReleased(ctx context.Context, owned map[int]bool, interval time.Duration, query func(context.Context) ([]ComputeProcess, error)) bool {
	for {
		rows, err := query(ctx)
		if err != nil {
			return ctx.Err() == nil
		}
		found := false
		for _, row := range rows {
			if owned[row.PID] {
				found = true
				break
			}
		}
		if !found {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}
