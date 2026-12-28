package worker

import (
	"encoding/json"
	"fmt"

	"logos.local/orchestrator/profiles"
)

// Findings of a share check. Only "fits" lets a node take the configuration. The node then calibrates the model itself.
const (
	shareFits            = "fits"
	shareOtherPlatform   = "other_platform"
	shareUnknownPlatform = "unknown_platform"
	shareUnknownHardware = "unknown_hardware"
	shareTooFewGPUs      = "too_few_gpus"
)

// shareProof is what the calibration of a node proved: the model ran on this platform
// with this tensor parallel size and this KV cache. KVMB is 0 if the calibration does not record it.
type shareProof struct {
	Model, Platform string
	TP              int64
	KVMB            float64
}

// shareTarget is a node that could take the configuration. GPUMB holds the memory of each GPU in the node pool.
type shareTarget struct {
	Provider int64
	Name     string
	Platform string
	Online   bool
	GPUMB    []float64
}

type ShareFinding struct {
	Provider int64  `json:"provider_id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
}

// shareProofFor says what the calibration of a model proved. The reason is not empty if it proved nothing a node could rely on.
// The tensor parallel size and the KV cache come from the calibration, never from the stored configuration.
// profile is the effective profile of the node.
func shareProofFor(model, platform string, profile profiles.Profile) (shareProof, string) {
	number := func(p profiles.Profile, key string) float64 {
		var n float64
		_ = json.Unmarshal(p[key], &n)
		return n
	}
	proof := shareProof{Model: model, Platform: platform}
	if platform == "" {
		return proof, "The platform of this node is not known yet."
	}
	if len(profile["calibration_id"]) == 0 || string(profile["calibration_id"]) == "null" {
		return proof, "The model has no successful calibration on this node."
	}
	var stale bool
	_ = json.Unmarshal(profile["calibration_stale"], &stale)
	if stale {
		return proof, "The calibration does not match the current settings of the node. Calibrate the model again to share it."
	}
	proof.TP = int64(number(profile, "tensor_parallel_size"))
	if proof.TP <= 0 {
		// Without a recorded size, the smallest tensor parallel size that ran is the one the model needs.
		var runs []profiles.Profile
		_ = json.Unmarshal(profile["calibrations_by_tp"], &runs)
		for _, run := range runs {
			if tp := int64(number(run, "tp")); tp > 0 && (proof.TP == 0 || tp < proof.TP) {
				proof.TP = tp
			}
		}
	}
	if proof.TP <= 0 {
		return proof, "The calibration does not record the tensor parallel size."
	}
	proof.KVMB = number(profile, "kv_budget_mb")
	return proof, ""
}

// checkShare says if a node could take the configuration. Only the platform and the number of GPUs can rule a node out:
// a node with fewer GPUs than the calibration needed cannot run the model, so it does not try.
// Memory is not checked. The node calibrates the model itself and the calibration shows if it runs.
func checkShare(proof shareProof, target shareTarget) ShareFinding {
	finding := func(status, reason string) ShareFinding {
		return ShareFinding{Provider: target.Provider, Name: target.Name, Status: status, Reason: reason}
	}
	switch {
	case target.Platform == "":
		return finding(shareUnknownPlatform, "No worker of this node has reported its platform yet.")
	case target.Platform != proof.Platform:
		return finding(shareOtherPlatform, fmt.Sprintf("The calibration ran on %s, this node is %s.", proof.Platform, target.Platform))
	case len(target.GPUMB) == 0:
		return finding(shareUnknownHardware, "The GPUs of this node are not known. Connect the worker to check them.")
	case int64(len(target.GPUMB)) < proof.TP:
		return finding(shareTooFewGPUs, fmt.Sprintf("The model needed %d GPUs in its calibration, the node pool has %d.", proof.TP, len(target.GPUMB)))
	}
	return finding(shareFits, "The node can take this configuration. Logos calibrates the model on the node before it serves requests.")
}

// Calibration states of a model on a node, as the list of shared nodes shows them.
const (
	calibrationDone     = "calibrated"
	calibrationOutdated = "outdated"
	calibrationNone     = "not_calibrated"
)

// calibrationOf says if the effective profile of a model on a node holds a current calibration.
func calibrationOf(profile profiles.Profile) string {
	if len(profile["calibration_id"]) == 0 || string(profile["calibration_id"]) == "null" {
		return calibrationNone
	}
	var stale bool
	_ = json.Unmarshal(profile["calibration_stale"], &stale)
	if stale {
		return calibrationOutdated
	}
	return calibrationDone
}
