package lane

import "testing"

func TestExplicitKVCountsEveryRank(t *testing.T) {
	// The launch option is per rank. The placement estimate is shared
	// across all selected GPUs before they are individually checked.
	profile := map[string]any{"residency_source": "hf", "base_residency_mb": 4000.0}
	for _, tc := range []struct {
		tp   int
		kv   string
		want float64
	}{
		{1, "4G", 8096},
		{4, "1G", 8096},
		{16, "512M", 12192},
	} {
		c, err := Decode(map[string]any{"model": "fixture", "vllm_config": map[string]any{"tensor_parallel_size": tc.tp, "kv_cache_memory_bytes": tc.kv}})
		if err != nil {
			t.Fatal(err)
		}
		if got := Estimate(c, profile); got != tc.want {
			t.Errorf("TP %d with %s per rank: got %.0f MiB, want %.0f MiB", tc.tp, tc.kv, got, tc.want)
		}
	}
}
