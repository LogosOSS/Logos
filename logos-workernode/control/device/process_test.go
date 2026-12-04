package device

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProcessTreeAllocationsAndSharedGPU(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"42/task/42/children": "43", "43/task/43/children": "", "42/smaps_rollup": "Pss: 4096 kB", "43/smaps_rollup": "Pss: 8192 kB", "42/status": "VmRSS: 20480 kB", "43/status": "VmRSS: 18432 kB"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := []ComputeProcess{{"gpu-a", 43, 40}, {"gpu-b", 45, 60}, {"gpu-a", os.Getpid(), 10}}
	v := processMemory(dir, 42, p)
	if v.Host != 12 || v.Source != "pss" || v.VRAM["gpu-a"] != 40 || !v.Occupied["gpu-b"] || v.Occupied["gpu-a"] {
		t.Fatal(v)
	}
	for _, k := range []string{"42/smaps_rollup", "43/smaps_rollup"} {
		if err := os.Remove(filepath.Join(dir, k)); err != nil {
			t.Fatal(err)
		}
	}
	v = processMemory(dir, 42, p)
	if v.Host != 38 || v.Source != "rss" {
		t.Fatal(v)
	}
}
