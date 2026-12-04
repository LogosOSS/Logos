package nightly

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestWorkerLimitsOriginalTelemetryContracts(t *testing.T) {
	raw, err := os.ReadFile("testdata/manual_limits.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Runtime  data
		Model    string
		Expected data
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err = d.Decode(&cases); err != nil {
		t.Fatal(err)
	}
	for index, c := range cases {
		limits, e := workerLimits(c.Runtime, c.Model, "", nil)
		if e != nil {
			t.Fatal(e)
		}
		got, e := json.Marshal(limits)
		if e != nil {
			t.Fatal(e)
		}
		want, _ := json.Marshal(c.Expected)
		if !bytes.Equal(got, want) {
			t.Errorf("runtime %d: got %s want %s", index, got, want)
		}
	}
	runtime := cases[1].Runtime
	if _, err := workerLimits(runtime, cases[1].Model, "missing", nil); err == nil {
		t.Fatal("missing explicit lane silently selected a replica")
	}
	limits, err := workerLimits(runtime, cases[1].Model, "warm", data{"kv_cache_dtype": "auto", "max_num_seqs": 8})
	if err != nil {
		t.Fatal(err)
	}
	if obj(limits["current"])["kv_cache_dtype"] != "auto" {
		t.Fatal("trial baseline lost to previous launch")
	}
	for _, overrides := range []data{{"max_num_batched_tokens": 1}, {"kv_cache_memory_bytes": "24G"}, {"tensor_parallel_size": 2}, {"attention_backend": "TURBOQUANT"}, {"kv_cache_dtype": "turboquant_k8v4", "attention_backend": "FLASH_ATTN"}} {
		if e := validateWorkerOverrides(overrides, limits, false); e == nil {
			t.Errorf("unsafe trial allowed %v", overrides)
		}
	}
	if e := validateWorkerOverrides(data{"max_num_batched_tokens": 8}, limits, false); e != nil {
		t.Fatal(e)
	}
}
