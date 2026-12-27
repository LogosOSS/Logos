package profiles

import (
	"encoding/json"
	"testing"
)

func parsed(t *testing.T, raw string) Profile {
	t.Helper()
	var p Profile
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestEffectiveProfileRetainsFootprintAndTracksSnapshotOrigin(t *testing.T) {
	id, source := int64(7), int64(9)
	key, changed, fp := "H1", "H2", "F"
	p := parsed(t, `{"calibrated_footprint_mb":120,"base_residency_mb":999,"tensor_parallel_size":2,"config_fingerprint":"F"}`)
	r := Record{Provider: 9, Revision: 3, Calibration: &id, Source: &source, LinkedKey: &key, ReportedKey: &key, Profile: p, Capability: parsed(t, `{"tensor_parallel_size":1}`)}
	out := r.Effective()
	if string(out["base_residency_mb"]) != "120" || string(out["sync_revision"]) != "3" || string(out["calibration_origin"]) != `"local"` || string(out["calibration_stale"]) != "true" {
		t.Fatal(out)
	}
	r.Fingerprint = &fp
	if string(r.Effective()["calibration_stale"]) != "false" {
		t.Fatal("own fingerprint")
	}
	r.ReportedKey = &changed
	if string(r.Effective()["calibration_stale"]) != "true" {
		t.Fatal("key change must be stale")
	}
	r.Provider = 39
	if string(r.Effective()["calibration_origin"]) != `"shared"` {
		t.Fatal("shared origin")
	}
	r.LinkedKey = nil
	if string(r.Effective()["calibration_origin"]) != `"legacy"` {
		t.Fatal("legacy origin")
	}
	if len((Record{Revision: 4}).Effective()) != 1 {
		t.Fatal("empty revision")
	}
}
func TestSelectionHonorsQuantumPerTPAndEffectiveKV(t *testing.T) {
	p := parsed(t, `{"calibrations_by_tp":[{"tp":2,"min_kv_cache_mb":1024,"max_kv_cache_mb":4096,"kv_cache_to_max_model_len_pairs":[{"kv_mb":2048,"max_model_len":8000},{"kv_mb":3072,"max_model_len":12000}]}]}`)
	for _, tc := range []struct {
		cap string
		ok  bool
	}{
		{`{"tensor_parallel_size":2,"max_model_len":4096,"kv_cache_memory_bytes":"1G"}`, false},
		{`{"tensor_parallel_size":"2","max_model_len":"8000","kv_cache_memory_bytes":"2G"}`, true},
		{`{"tensor_parallel_size":2,"max_model_len":8192,"kv_cache_memory_bytes":"2G"}`, false},
		{`{"tensor_parallel_size":2,"max_model_len":8192,"kv_cache_memory_bytes":"3072M"}`, true},
		{`{"tensor_parallel_size":4}`, false},
		{`{"tensor_parallel_size":2,"kv_cache_memory_bytes":"9G"}`, false},
		{`{}`, true},
	} {
		choice := Chosen(parsed(t, tc.cap), nil)
		if choice.Covered(p) != tc.ok {
			t.Fatal(tc)
		}
	}
	if !Chosen(parsed(t, `{"tensor_parallel_size":2}`), parsed(t, `{"tensor_parallel_size":4}`)).Covered(p) {
		t.Fatal("capability must take precedence")
	}
	for _, v := range []string{"1e2", "-10G", "NaN", "5T"} {
		if _, ok := memoryMB(json.RawMessage(v)); ok {
			t.Fatal(v)
		}
	}
}

func TestOnlyLinkedCalibrationProvidesRuntimeIdentity(t *testing.T) {
	id := int64(17)
	key, fp, version := "same-key", "measured-plan", "0.34.0"
	stored := parsed(t, `{"config_fingerprint":"current-plan","calibration_runtime":{"vllm_version":"echo"}}`)
	rec := Record{Profile: stored, Calibration: &id, LinkedKey: &key, LinkedFingerprint: &fp, LinkedVersion: &version}
	out := rec.Effective()
	runtime := parsed(t, string(out["calibration_runtime"]))
	if sqlText(runtime, "config_fingerprint") != fp || sqlText(runtime, "vllm_version") != version {
		t.Fatalf("wrong linked runtime %s", out["calibration_runtime"])
	}
	report, persisted, _ := profileSources(out)
	if report["calibration_runtime"] != nil || persisted["calibration_runtime"] != nil {
		t.Fatal("echo retained calibration identity")
	}
	for name, change := range map[string]func(*Record){
		"missing":        func(r *Record) { r.Calibration = nil },
		"invalidated":    func(r *Record) { r.Invalidated = true },
		"no fingerprint": func(r *Record) { r.LinkedFingerprint = nil },
		"no version":     func(r *Record) { r.LinkedVersion = new(string) },
	} {
		t.Run(name, func(t *testing.T) {
			r := rec
			change(&r)
			if got := r.Effective()["calibration_runtime"]; got != nil {
				t.Fatalf("unbound runtime %s", got)
			}
		})
	}
}
