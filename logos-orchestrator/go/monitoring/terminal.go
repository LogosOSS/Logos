package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/worker"
)

// LogCluster reports the local fleet without scraping providers or logging
// worker identities. MetricsSnapshot releases the registry lock before I/O.
func (m *Metrics) LogCluster(ctx context.Context, logger *log.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			logger.Print(clusterSummary(m.workers.MetricsSnapshot()))
		}
	}
}

func clusterSummary(workers []worker.WorkerMetrics, queued int) string {
	var vram, ram memoryTotal
	for _, w := range workers {
		gpu := readGPUMemory(w)
		if gpu.free >= 0 && gpu.free <= gpu.total {
			vram.add(gpu.used, gpu.total)
		}
		var host struct {
			Used  *float64 `json:"used_mb"`
			Total float64  `json:"total_mb"`
		}
		if json.Unmarshal(w.Runtime["host_memory"], &host) == nil && host.Used != nil {
			ram.add(*host.Used, host.Total)
		}
	}
	return fmt.Sprintf("cluster workers=%s queued=%s vram=%s ram=%s",
		formatNumber(float64(len(workers))), formatNumber(float64(queued)),
		vram.summary(len(workers)), ram.summary(len(workers)))
}

type memoryTotal struct {
	used, total float64
	reports     int
}

func (m *memoryTotal) add(used, total float64) {
	if total > 0 && used >= 0 && used <= total {
		m.used += used
		m.total += total
		m.reports++
	}
}

// A subtotal would make the fleet look smaller when a status frame is missing.
func (m memoryTotal) summary(workers int) string {
	if m.reports == 0 || m.reports != workers {
		return "?"
	}
	return formatMemoryUsage(m.used, m.total)
}

func formatMemoryUsage(used, total float64) string {
	pct := 0.0
	if total > 0 {
		pct = used / total * 100
	}
	return fmt.Sprintf("%s/%s (%.0f %%)", formatBytes(used), formatBytes(total), pct)
}

func formatBytes(mb float64) string {
	switch {
	case mb >= 1024*1024:
		return decimal(mb/(1024*1024), 1) + " TB"
	case mb >= 1024:
		return decimal(mb/1024, 1) + " GB"
	default:
		return decimal(mb, 0) + " MB"
	}
}

func formatNumber(n float64) string {
	if math.Abs(n) < 1 {
		return "0"
	}
	return decimal(math.Trunc(n), 0)
}

// Terminal output uses German separators regardless of the host locale.
func decimal(value float64, decimals int) string {
	whole, fraction, _ := strings.Cut(strconv.FormatFloat(value, 'f', decimals, 64), ".")
	digits, negative := strings.CutPrefix(whole, "-")
	var out strings.Builder
	if negative {
		out.WriteByte('-')
	}
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out.WriteByte('.')
		}
		out.WriteByte(digits[i])
	}
	if fraction != "" {
		out.WriteByte(',')
		out.WriteString(fraction)
	}
	return out.String()
}
