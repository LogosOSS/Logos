package device

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const sample = "0, GPU-a, RTX 5000, 2048, 16384, 0, 35, 29.0, 7.5\n1, GPU-b, RTX 5000, 2048, 16384, [N/A], [N/A], [N/A], 7.5\n2, GPU-c, RTX 5000, [GPU is lost], [GPU is lost], [GPU is lost], [GPU is lost], [GPU is lost], 7.5\n"

func TestNvidiaHealthAndMemory(t *testing.T) {
	s := ParseNvidia(sample)
	if s.Mode != "nvidia" || !s.TelemetryAvailable || s.Total != 32768 || s.Used != 4096 || s.Free != 28672 || !slices.Equal(s.Faulted, []int{2}) {
		t.Fatal(s)
	}
	if *s.Devices[0].Extra.ComputeCapability != "7.5" || s.Devices[1].Health != "degraded" || s.Devices[1].Utilization != nil || s.Devices[1].Power != nil {
		t.Fatal(s)
	}
	if !strings.Contains(s.Degraded, "gpu1: missing utilization, temperature; gpu2: faulted (GPU is lost)") {
		t.Fatal(s.Degraded)
	}
	s = ParseNvidia("bad\n?, x, y, 0, 0, 0, 0, 0\n0, GPU-0, A100, 8, 9, 0, [GPU requires reset], [N/A]")
	if s.Devices[0].Health != "faulted" || s.Devices[0].Free != 1 || s.Devices[0].Extra.ComputeCapability != nil {
		t.Fatal(s)
	}
}
func TestOldDriversAndFailedSamples(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", root)
	s := NewNvidiaAt(filepath.Join(root, "nvidia-smi"))
	if s.Poll(t.Context()) || s.Snapshot().Degraded != "nvidia-smi not found" {
		t.Fatal(s.Snapshot())
	}
	os.WriteFile(filepath.Join(root, "nvidia-smi"), []byte("#!/bin/sh\ncase \"$1\" in *compute_cap*) exit 1 ;; esac\necho '0, GTX, RTX, 1, 2, 0, 2, [N/A]'"), 0755)
	s = NewNvidiaAt(filepath.Join(root, "nvidia-smi"))
	if !s.Poll(t.Context()) || s.Snapshot().Free != 1 {
		t.Fatal(s.Snapshot())
	}
	s.query = func(context.Context) (string, error) { return "", errors.New("temporarily unavailable") }
	if s.Poll(t.Context()) || s.Snapshot().Free != 1 {
		t.Fatal("discarded prior valid reading")
	}
}
func TestOvertakenPollCannotOverwriteNewerMemory(t *testing.T) {
	var count atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	s := Sampler{query: func(context.Context) (string, error) {
		if count.Add(1) == 1 {
			close(started)
			<-release
			return "0, a, A100, 2048, 8192, 0, 35, 42", nil
		}
		return "0, a, A100, 4096, 8192, 0, 35, 42", nil
	}}
	done := make(chan bool, 1)
	go func() { done <- s.Poll(t.Context()) }()
	<-started
	if !s.Poll(t.Context()) {
		t.Fatal("poll failed")
	}
	close(release)
	<-done
	if s.Snapshot().Free != 4096 {
		t.Fatal("older sample replaced the fresh one")
	}
}
func BenchmarkGPUSnapshot(b *testing.B) {
	s := Sampler{query: func(context.Context) (string, error) { return sample, nil }}
	for b.Loop() {
		s.Poll(b.Context())
		if _, err := json.Marshal(s.Snapshot()); err != nil {
			b.Fatal(err)
		}
	}
}
func TestFreshHealthUpdatesInventoryFromSameDriverReading(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "nvidia-smi")
	script := "#!/bin/sh\necho '0, GPU-a, A100, 12, 20, 6, 40, 100, 8.0, 8, 41'\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	s := NewNvidiaAt(bin)
	h := s.LiveHealth()
	health, err := h.Read(t.Context())
	if err != nil || health["healthy"] != true || s.Snapshot().Free != 8 || s.Snapshot().Devices[0].ID != "GPU-a" {
		t.Fatal(health, s.Snapshot(), err)
	}
	if err := os.WriteFile(bin, []byte(strings.Replace(script, ", 8, 41", ", [Error], 41", 1)), 0700); err != nil {
		t.Fatal(err)
	}
	health, err = h.Read(t.Context())
	if err != nil || health["reason_code"] != "gpu-error" {
		t.Fatal(health, err)
	}
}
