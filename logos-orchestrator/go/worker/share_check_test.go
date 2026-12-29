package worker

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"logos.local/orchestrator/profiles"
)

func shareProfile(t *testing.T, raw string) profiles.Profile {
	t.Helper()
	var p profiles.Profile
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A calibration that succeeded with two GPUs and a KV cache of 4 GiB.
const calibratedTP2 = `{"calibration_id":5,"calibration_stale":false,"tensor_parallel_size":2,"kv_budget_mb":4096}`

func TestShareProofIsTheCalibrationOfTheNode(t *testing.T) {
	for name, c := range map[string]struct {
		platform, profile, reason string
		tp                        int64
		kv                        float64
	}{
		"calibrated":          {"cuda", calibratedTP2, "", 2, 4096},
		"no kv recorded":      {"cuda", `{"calibration_id":5,"calibration_stale":false,"tensor_parallel_size":1}`, "", 1, 0},
		"smallest run":        {"cuda", `{"calibration_id":5,"calibration_stale":false,"calibrations_by_tp":[{"tp":4},{"tp":2},{"tp":8}]}`, "", 2, 0},
		"never calibrated":    {"cuda", `{"tensor_parallel_size":2}`, "no successful calibration", 0, 0},
		"calibration removed": {"cuda", `{"calibration_id":null,"tensor_parallel_size":2}`, "no successful calibration", 0, 0},
		"stale calibration":   {"cuda", strings.Replace(calibratedTP2, `"calibration_stale":false`, `"calibration_stale":true`, 1), "does not match", 0, 0},
		"unknown platform":    {"", calibratedTP2, "not known yet", 0, 0},
		"no tp recorded":      {"cuda", `{"calibration_id":5,"calibration_stale":false}`, "does not record", 0, 0},
	} {
		proof, reason := shareProofFor("m", c.platform, shareProfile(t, c.profile))
		if (c.reason == "") != (reason == "") || !strings.Contains(reason, c.reason) {
			t.Fatal(name, reason)
		}
		if c.reason == "" && (proof.TP != c.tp || proof.KVMB != c.kv || proof.Platform != c.platform) {
			t.Fatal(name, proof)
		}
	}
}

func TestShareProofIgnoresTheStoredConfiguration(t *testing.T) {
	// shareProofFor takes no configuration: a node that runs TP 2 proves TP 2, whatever its overrides say.
	proof, reason := shareProofFor("m", "cuda", shareProfile(t, calibratedTP2))
	if reason != "" || proof.TP != 2 {
		t.Fatal(proof, reason)
	}
}

func TestShareCheckRulesOutOnlyANodeWithTooFewGPUs(t *testing.T) {
	proof := shareProof{Model: "m", Platform: "cuda", TP: 2, KVMB: 4096}
	for name, c := range map[string]struct {
		target shareTarget
		status string
	}{
		"node with one GPU (TP 1)":      {shareTarget{Platform: "cuda", GPUMB: []float64{80000}}, shareTooFewGPUs},
		"node with two GPUs":            {shareTarget{Platform: "cuda", GPUMB: []float64{24000, 24000}}, shareFits},
		"two small GPUs still try":      {shareTarget{Platform: "cuda", GPUMB: []float64{8000, 8000}}, shareFits},
		"more GPUs than needed":         {shareTarget{Platform: "cuda", GPUMB: []float64{8000, 24000, 24000}}, shareFits},
		"other platform":                {shareTarget{Platform: "metal", GPUMB: []float64{96000, 96000}}, shareOtherPlatform},
		"platform not reported":         {shareTarget{GPUMB: []float64{96000, 96000}}, shareUnknownPlatform},
		"offline node without hardware": {shareTarget{Platform: "cuda"}, shareUnknownHardware},
	} {
		c.target.Provider, c.target.Name = 9, "n"
		got := checkShare(proof, c.target)
		if got.Status != c.status || got.Reason == "" || got.Provider != 9 {
			t.Fatal(name, got)
		}
	}
}

func TestMetalSharesOnlyWithMetal(t *testing.T) {
	proof := shareProof{Model: "m", Platform: "metal", TP: 1}
	if got := checkShare(proof, shareTarget{Platform: "metal", GPUMB: []float64{36864}}); got.Status != shareFits {
		t.Fatal(got)
	}
	if got := checkShare(proof, shareTarget{Platform: "cuda", GPUMB: []float64{80000}}); got.Status != shareOtherPlatform {
		t.Fatal(got)
	}
}

func TestPoolMemoryFollowsTheSelector(t *testing.T) {
	gpus := []map[string]any{{"index": float64(0), "total_mb": 24000.0}, {"index": 1, "total_mb": 16000.0}, {"index": float64(2), "total_mb": nil}}
	for selector, want := range map[string]string{"": "24000,16000", "all": "24000,16000", "ALL": "24000,16000", "none": "", "0": "24000", "1, 0": "24000,16000", "5": "", "x": ""} {
		var got []string
		for _, mb := range poolMemory(gpus, selector) {
			got = append(got, strconv.FormatFloat(mb, 'f', 0, 64))
		}
		if strings.Join(got, ",") != want {
			t.Fatal(selector, got, want)
		}
	}
}
