package main

import (
	"os"
	"slices"
	"testing"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestLocalModelExpressIsPerModelAndRecalibrates(t *testing.T) {
	const loader = "--load-format=modelexpress"
	w, err := settings.Decode([]byte(`
logos:
  capabilities_models: [fixture]
engines:
  vllm:
    model_overrides:
      fixture:
        tensor_parallel_size: 1
        extra_args: [--load-format=modelexpress]
        env_overrides:
          MX_INSTANT_TENSOR: "1"
          MX_P2P_METADATA: "0"
`))
	if err != nil {
		t.Fatal(err)
	}
	c, err := lane.Decode(map[string]any{"model": "fixture", "vllm_config": map[string]any{"vllm_binary": os.Args[0]}})
	if err != nil {
		t.Fatal(err)
	}
	launch := func(model string) lane.Launch {
		t.Helper()
		source := c
		source.Model = model
		configured, err := source.WithOverrides(w.Engines.VLLM.Overrides[model], false)
		if err != nil {
			t.Fatal(err)
		}
		spec, err := configured.Launch(w, 7843, nil, 16384, "7.5", "")
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	selected := launch("fixture")
	if !slices.Contains(selected.Args, loader) || selected.Env["MX_P2P_METADATA"] != "0" || selected.Env["MX_INSTANT_TENSOR"] != "1" {
		t.Fatal("missing local weight loader settings")
	}
	if slices.Contains(launch("other").Args, loader) {
		t.Fatal("unrelated model inherited the loader")
	}
	hw := device.ParseNvidia("0, gpu-a, fixture, 0, 16384, 0, 40, 100, 7.5")
	entry := settings.ModelEntry{Name: "fixture", Overrides: w.Engines.VLLM.Overrides["fixture"]}
	key := calibrationKey(&w, entry, hw, "0.36.0")
	entry.Overrides = map[string]any{"tensor_parallel_size": 1}
	if key.Hash == calibrationKey(&w, entry, hw, "0.36.0").Hash {
		t.Fatal("native profile reused for a different loader")
	}
}
