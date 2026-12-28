package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"logos.local/worker/settings"
)

func TestPrecheckScopesHubMetadataAndCacheToCheckpointDirectory(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.EscapedPath() {
		case "/api/models/owner/model/revision/pinned":
			fmt.Fprint(w, `{"siblings":[
				{"rfilename":"model.gguf","size":123},
				{"rfilename":"formats/bf16/model.safetensors.index.json"},
				{"rfilename":"formats/bf16/shards/host.safetensors","size":200},
				{"rfilename":"formats/bf16/device.safetensors","size":800},
				{"rfilename":"formats/bf16/other/model.safetensors.index.json"},
				{"rfilename":"formats/fp8/model.safetensors","size":400},
				{"rfilename":"formats/fp8/other/model.safetensors","size":999},
				{"rfilename":"formats/fp8-old/model.safetensors","size":999}
			]}`)
		case "/owner/model/resolve/pinned/config.json":
			w.Header().Set("X-Error-Code", "EntryNotFound")
			w.WriteHeader(http.StatusNotFound)
		case "/owner/model/resolve/pinned/formats/bf16/model.safetensors.index.json":
			fmt.Fprint(w, `{"weight_map":{"model.ple_embedding.weight":"shards/host.safetensors","dense.weight":"device.safetensors"}}`)
		case "/owner/model/resolve/pinned/formats/bf16/config.json":
			fmt.Fprint(w, `{"architectures":["Qwen4MoeForConditionalGeneration"],"text_config":{"ple_layer_ids":[1],"max_position_embeddings":8192}}`)
		case "/owner/model/resolve/pinned/formats/fp8/config.json":
			fmt.Fprint(w, `{"quantization_config":{"quant_method":"fp8"},"max_position_embeddings":4096}`)
		default:
			t.Error(r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("HF_ENDPOINT", server.URL)
	t.Setenv("HF_HUB_OFFLINE", "0")
	t.Setenv("HF_TOKEN", "")
	t.Setenv("LOGOS_STATE_DIR", t.TempDir())
	e := newLaneEngine(settings.Defaults())
	e.gpu = simulatedInventory(t)
	check := func(extra ...string) map[string]any {
		plan := map[string]any{"extra_args": append([]string{"--revision=pinned"}, extra...)}
		return e.compatibilityPrecheck(t.Context(), "owner/model", plan)
	}
	if invalid := check("--hf-subfolder="); invalid["unsupported_reason"] != "invalid-hf-subfolder" {
		t.Fatal(invalid)
	}
	for range 2 {
		if root := check(); root["unsupported_reason"] != "model-config-not-found" {
			t.Fatal(root)
		}
		bf16 := check("--hf-subfolder=formats/bf16")
		if bf16["weight_bytes"] != 800 || bf16["host_resident_bytes"] != 200 || bf16["max_context_length"] != 8192 || bf16["unsupported_reason"] != nil {
			t.Fatal(bf16)
		}
		fp8 := check("--hf-subfolder=formats/fp8")
		if fp8["weight_bytes"] != 400 || fp8["host_resident_bytes"] != nil || fp8["quantization_method"] != "fp8" || fp8["max_context_length"] != 4096 {
			t.Fatal(fp8)
		}
	}
	if requests.Load() != 7 {
		t.Fatalf("expected three inventories, three configs and one index, got %d requests", requests.Load())
	}
}

func TestHubConfigLookupDistinguishesMissingFileFromInaccessibleRepo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/owner/missing":
			w.Header().Set("X-Error-Code", "RepoNotFound")
			w.WriteHeader(http.StatusNotFound)
		case "/api/models/owner/model":
			fmt.Fprint(w, `{"siblings":[{"rfilename":"model.safetensors","size":100}]}`)
		case "/owner/model/resolve/main/config.json", "/owner/model/resolve/main/empty/config.json":
			w.WriteHeader(http.StatusNotFound)
		default:
			t.Error(r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	t.Setenv("HF_ENDPOINT", server.URL)
	t.Setenv("HF_HUB_OFFLINE", "0")
	t.Setenv("HF_TOKEN", "")
	for _, tc := range []struct{ name, dir, source string }{
		{"owner/missing", "bf16", "error:model-not-found-or-unauthorized"},
		{"owner/model", "", "hf"},
		{"owner/model", "empty", "error:model-config-not-found"},
		{"owner/model", "../outside", "error:no-data"},
	} {
		meta := fetchModelMetadata(t.Context(), tc.name, modelSource{subfolder: tc.dir}, hubEnvironment(nil))
		if meta["source"] != tc.source {
			t.Errorf("%s subfolder %q: got %v, want %s", tc.name, tc.dir, meta, tc.source)
		}
	}
}
