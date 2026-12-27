package monitoring

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"testing"
	"testing/synctest"
	"time"

	"logos.local/orchestrator/worker"
)

func TestFormatBytes(t *testing.T) {
	for _, tc := range []struct {
		name string
		mb   float64
		want string
	}{
		{"small_mb_stays_mb", 512, "512 MB"},
		{"zero_mb", 0, "0 MB"},
		{"large_mb_with_german_separator", 1023, "1.023 MB"},
		{"one_gb", 1024, "1,0 GB"},
		{"large_gb_value", 91657, "89,5 GB"},
		{"another_gb_value", 98280, "96,0 GB"},
		{"terabyte_threshold", 1048576, "1,0 TB"},
		{"large_tb", 2097152, "2,0 TB"},
		{"fractional_mb", 1.5, "2 MB"},
		{"just_below_gb_threshold", 1023.9, "1.024 MB"},
		{"negative_returns_gracefully", -100, "-100 MB"},
		{"round_half_even", 2.5, "2 MB"},
		{"group_fractional_tb", 1234.5 * 1024 * 1024, "1.234,5 TB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatBytes(tc.mb); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatNumber(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value float64
		want  string
	}{
		{"simple_number", 1000, "1.000"},
		{"large_number", 1234567, "1.234.567"},
		{"no_separator_needed", 999, "999"},
		{"zero", 0, "0"},
		{"negative", -1000, "-1.000"},
		{"float_is_truncated", 1234567.0, "1.234.567"},
		{"truncate_fraction", 999.99, "999"},
		{"negative_fraction", -0.8, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatNumber(tc.value); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatMemoryUsage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		used, total float64
		want        string
	}{
		{"typical_vram_usage", 22016, 98280, "21,5 GB/96,0 GB (22 %)"},
		{"zero_total_avoids_division", 0, 0, "0 MB/0 MB (0 %)"},
		{"uses_format_bytes_for_both_halves", 512, 2048, "512 MB/2,0 GB (25 %)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatMemoryUsage(tc.used, tc.total); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClusterSummaryRequiresCompleteTotals(t *testing.T) {
	workers := []worker.WorkerMetrics{
		{ID: "example-one", Runtime: map[string]json.RawMessage{
			"devices":     json.RawMessage(`{"total_memory_mb":256,"used_memory_mb":128,"free_memory_mb":64}`),
			"host_memory": json.RawMessage(`{"used_mb":1024,"total_mb":4096}`),
		}},
		{ID: "example-two", Runtime: map[string]json.RawMessage{
			"devices":     json.RawMessage(`{"total_memory_mb":1792}`),
			"capacity":    json.RawMessage(`{"free_memory_mb":1408}`),
			"host_memory": json.RawMessage(`{"used_mb":3072,"total_mb":4096}`),
		}},
	}
	const both = "cluster workers=2 queued=1.023 vram=512 MB/2,0 GB (25 %) ram=4,0 GB/8,0 GB (50 %)"
	if got := clusterSummary(workers, 1023); got != both {
		t.Fatal(got)
	}
	delete(workers[1].Runtime, "capacity")
	const partial = "cluster workers=2 queued=0 vram=? ram=4,0 GB/8,0 GB (50 %)"
	if got := clusterSummary(workers, 0); got != partial {
		t.Fatal(got)
	}
	workers[1].Runtime["host_memory"] = json.RawMessage(`{"total_mb":4096}`)
	if got := clusterSummary(workers, 0); got != "cluster workers=2 queued=0 vram=? ram=?" {
		t.Fatal(got)
	}
}

func TestClusterLogStopsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var buf bytes.Buffer
		metrics := Metrics{workers: worker.NewRegistry(time.Minute)}
		go metrics.LogCluster(ctx, log.New(&buf, "", 0))
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := buf.String(); got != "cluster workers=0 queued=0 vram=? ram=?\n" {
			t.Fatalf("unexpected cluster output %q", got)
		}
	})
}

func TestClusterSummaryRejectsMalformedTelemetry(t *testing.T) {
	workers := []worker.WorkerMetrics{{Runtime: map[string]json.RawMessage{
		"devices":     json.RawMessage(`{"total_memory_mb":8192,"used_memory_mb":"unknown"}`),
		"host_memory": json.RawMessage(`{"total_mb":4096,"used_mb":"unknown"}`),
	}}}
	const want = "cluster workers=1 queued=0 vram=? ram=?"
	if got := clusterSummary(workers, 0); got != want {
		t.Error(got)
	}
	workers[0].Runtime["devices"] = json.RawMessage(`{"total_memory_mb":8192}`)
	workers[0].Runtime["capacity"] = json.RawMessage(`{"free_memory_mb":"unknown"}`)
	if got := clusterSummary(workers, 0); got != want {
		t.Error(got)
	}
}

func TestClusterSummaryRejectsImpossibleOccupancy(t *testing.T) {
	for _, devices := range []string{
		`{"total_memory_mb":256,"used_memory_mb":257}`,
		`{"total_memory_mb":256,"free_memory_mb":257}`,
		`{"total_memory_mb":256,"free_memory_mb":-1}`,
	} {
		workers := []worker.WorkerMetrics{{Runtime: map[string]json.RawMessage{
			"devices":     json.RawMessage(devices),
			"host_memory": json.RawMessage(`{"total_mb":4096,"used_mb":4097}`),
		}}}
		if got := clusterSummary(workers, 0); got != "cluster workers=1 queued=0 vram=? ram=?" {
			t.Error(got)
		}
	}
}
