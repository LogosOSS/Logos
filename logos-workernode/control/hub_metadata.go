package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var modelPart = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func modelHubPath(name string) (string, error) {
	parts := strings.Split(name, "/")
	if len(parts) > 2 {
		return "", fmt.Errorf("invalid model id")
	}
	for _, p := range parts {
		if !modelPart.MatchString(p) || strings.Contains(p, "..") || strings.Contains(p, "--") {
			return "", fmt.Errorf("invalid model id")
		}
	}
	return strings.Join(parts, "/"), nil
}

func hubJSONToken(ctx context.Context, endpoint, path, token string) (map[string]any, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+path, nil)
	if err != nil {
		return nil, 0, "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 6 {
			return fmt.Errorf("too many Hub redirects")
		}
		if r.URL.Host != via[0].URL.Host {
			r.Header.Del("Authorization")
		}
		return nil
	}}
	res, err := client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer res.Body.Close()
	code := res.Header.Get("X-Error-Code")
	if res.StatusCode != 200 {
		return nil, res.StatusCode, code, fmt.Errorf("Hub returned HTTP %d", res.StatusCode)
	}
	var out map[string]any
	dec := json.NewDecoder(io.LimitReader(res.Body, 64<<20))
	dec.UseNumber()
	err = dec.Decode(&out)
	return out, res.StatusCode, code, err
}

func classifyModel(tag string, arches []string, modelType string) string {
	kinds := map[string]string{"text-generation": "generative", "text2text-generation": "generative", "image-text-to-text": "generative", "feature-extraction": "pooling", "sentence-similarity": "pooling", "text-classification": "classification", "text-ranking": "reranking", "automatic-speech-recognition": "transcription"}
	if kind := kinds[tag]; kind != "" {
		return kind
	}
	for _, pair := range [][2]string{{"Whisper", "transcription"}, {"ForSequenceClassification", "classification"}, {"Reranker", "reranking"}, {"Embedding", "pooling"}, {"ForTextEncoding", "pooling"}, {"RewardModel", "pooling"}} {
		for _, a := range arches {
			if strings.Contains(a, pair[0]) {
				return pair[1]
			}
		}
	}
	if slices.Contains([]string{"whisper", "wav2vec2", "speech_to_text", "seamless_m4t", "moonshine"}, strings.ToLower(modelType)) {
		return "transcription"
	}
	return "generative"
}

func dtypeBytes(s string) int {
	switch strings.ToLower(s) {
	case "float32", "fp32":
		return 4
	case "float8_e4m3fn", "float8_e5m2", "fp8_e4m3", "fp8_e5m2", "fp8", "int8", "float8":
		return 1
	}
	return 2
}

func modelGeometry(config map[string]any) map[string]any {
	result := map[string]any{}
	text, _ := config["text_config"].(map[string]any)
	v := map[string]any{}
	maps.Copy(v, text)
	maps.Copy(v, config)
	result["architectures"] = config["architectures"]
	result["model_type"] = config["model_type"]
	result["torch_dtype"] = v["torch_dtype"]
	if q, ok := v["quantization_config"].(map[string]any); ok {
		result["quantization_method"] = q["quant_method"]
	}
	maxLen, ok := nodeInt(v["max_position_embeddings"])
	if ok && maxLen > 0 {
		rope, _ := v["rope_scaling"].(map[string]any)
		kind := cmp.Or(stringField(rope, "type"), stringField(rope, "rope_type"))
		original, _ := nodeInt(rope["original_max_position_embeddings"])
		if (kind == "yarn" || kind == "linear") && original == maxLen {
			if factor, ok := finiteNumber(rope["factor"]); ok {
				maxLen = int(float64(maxLen) * factor)
			}
		}
		result["max_context_length"] = maxLen
	}
	for _, k := range []string{"kv_lora_rank", "state_size", "mamba_d_state", "layers_block_type"} {
		if v[k] != nil {
			return result
		}
	}
	layers, _ := nodeInt(v["num_hidden_layers"])
	heads, _ := nodeInt(v["num_attention_heads"])
	kvHeads, _ := nodeInt(v["num_key_value_heads"])
	if kvHeads == 0 {
		kvHeads = heads
	}
	dim, _ := finiteNumber(v["head_dim"])
	if dim == 0 && heads > 0 {
		hidden, _ := nodeInt(v["hidden_size"])
		dim = float64(hidden) / float64(heads)
	}
	if layers > 0 && kvHeads > 0 && dim > 0 {
		result["num_hidden_layers"] = layers
		result["num_key_value_heads"] = kvHeads
		result["kv_head_dim"] = dim
		result["kv_per_token_bytes"] = int(2 * float64(layers) * float64(kvHeads) * dim * float64(dtypeBytes(stringField(v, "torch_dtype"))))
	}
	return result
}

func repositoryError(code int, hint string) string {
	if hint == "GatedRepo" {
		return "error:model-gated"
	}
	if hint == "RepoNotFound" || code == 404 || code == 401 && hint == "RepositoryNotFound" {
		return "error:model-not-found-or-unauthorized"
	}
	return ""
}

// Host-resident PLE tables are loaded from disk but never claim GPU VRAM.
// A mixed shard, an unrecognized architecture or an incomplete index must
// continue to count against the GPU budget.
func hostTableBytes(config, index map[string]any, sizes map[string]int) int {
	arches, _ := textList(config["architectures"])
	if !slices.ContainsFunc(arches, func(arch string) bool {
		return arch == "Qwen4ExpForCausalLM" || arch == "Qwen4ExpForConditionalGeneration" || arch == "Qwen4MoeForConditionalGeneration"
	}) {
		return 0
	}
	layers := config["ple_layer_ids"]
	if layers == nil {
		text, _ := config["text_config"].(map[string]any)
		layers = text["ple_layer_ids"]
	}
	enabled, _ := layers.([]any)
	if len(enabled) == 0 {
		return 0
	}
	weights, _ := index["weight_map"].(map[string]any)
	other := map[string]bool{}
	for tensor, value := range weights {
		file, ok := value.(string)
		if !ok || file == "" {
			return 0
		}
		other[file] = other[file] || !strings.Contains("."+tensor+".", ".ple_embedding.")
	}
	total := 0
	for file, mixed := range other {
		if !mixed {
			if sizes[file] <= 0 {
				return 0
			}
			total += sizes[file]
		}
	}
	return total
}

func fetchModelMetadata(ctx context.Context, name string, source modelSource, env map[string]string) map[string]any {
	revision, subfolder := source.revision, source.subfolder
	if _, err := modelHubPath(name); err != nil || subfolder != "" && !validSubfolder(subfolder) {
		return map[string]any{"source": "error:no-data"}
	}
	if hubOffline(env["HF_HUB_OFFLINE"]) {
		return map[string]any{"source": "error:no-data"}
	}
	endpoint := cmp.Or(env["HF_ENDPOINT"], "https://huggingface.co")
	path := "/api/models/" + name
	if revision != "" {
		path += "/revision/" + url.PathEscape(revision)
	}
	info, code, hint, _ := hubJSONToken(ctx, endpoint, path+"?blobs=true", env["HF_TOKEN"])
	if source := repositoryError(code, hint); source != "" {
		return map[string]any{"source": source}
	}
	dir := ""
	if subfolder != "" {
		dir = subfolder + "/"
	}
	prefix := "/" + name + "/resolve/" + url.PathEscape(cmp.Or(revision, "main")) + "/" + dir
	files, _ := info["siblings"].([]any)
	sizes := map[string]int{}
	var tensors, index []string
	for _, f := range files {
		m, _ := f.(map[string]any)
		file, inside := strings.CutPrefix(stringField(m, "rfilename"), dir)
		if !inside {
			continue
		}
		size, _ := nodeInt(m["size"])
		if size > 0 {
			sizes[file] = size
		}
		// The index can reference nested shards by relative path. Only
		// direct children are candidates for the index or unsharded model.
		if strings.Contains(file, "/") {
			continue
		}
		if size > 0 && strings.HasSuffix(file, ".safetensors") {
			tensors = append(tensors, file)
		}
		if strings.HasSuffix(file, ".safetensors.index.json") {
			index = append(index, file)
		}
	}
	weights := 0
	var idx map[string]any
	if len(index) == 1 {
		idx, _, _, _ = hubJSONToken(ctx, endpoint, prefix+url.PathEscape(index[0]), env["HF_TOKEN"])
		if idx != nil {
			metadata, _ := idx["metadata"].(map[string]any)
			weights, _ = nodeInt(metadata["total_size"])
			if weights <= 0 {
				files := map[string]bool{}
				table, _ := idx["weight_map"].(map[string]any)
				for _, path := range table {
					if name, ok := path.(string); ok {
						files[name] = true
					}
				}
				weights = 0
				for f := range files {
					if sizes[f] == 0 {
						weights = 0
						break
					}
					weights += sizes[f]
				}
			}
		} else if len(tensors) == 1 {
			weights = sizes[tensors[0]]
		}
	} else if len(tensors) == 1 {
		weights = sizes[tensors[0]]
	}
	config, code, hint, _ := hubJSONToken(ctx, endpoint, prefix+"config.json", env["HF_TOKEN"])
	if code == http.StatusNotFound && (hint == "EntryNotFound" || hint == "" && subfolder != "") {
		return map[string]any{"source": "error:model-config-not-found"}
	}
	if source := repositoryError(code, hint); source != "" {
		if code != 404 || hint != "" {
			return map[string]any{"source": source}
		}
	}
	m := modelGeometry(config)
	if tag := stringField(info, "pipeline_tag"); tag != "" {
		m["pipeline_tag"] = tag
	}
	if weights > 0 {
		m["weight_bytes"] = weights
		if host := hostTableBytes(config, idx, sizes); host > 0 {
			m["host_resident_bytes"] = host
		}
	}
	m["source"] = "hf"
	if weights == 0 && m["pipeline_tag"] == nil && m["architectures"] == nil && m["model_type"] == nil && m["kv_per_token_bytes"] == nil && m["max_context_length"] == nil {
		m["source"] = "error:no-data"
	}
	return m
}

type metadataCache struct {
	mu   sync.Mutex
	rows map[string]map[string]any
}

func (c *metadataCache) get(ctx context.Context, name string, source modelSource, env map[string]string) map[string]any {
	rev, subfolder := source.revision, source.subfolder
	key := name
	if subfolder != "" {
		key += "#" + subfolder
	}
	if rev != "" {
		key += "@" + rev
	}
	if env["HF_ENDPOINT"] != os.Getenv("HF_ENDPOINT") || env["HF_TOKEN"] != os.Getenv("HF_TOKEN") {
		key += ":" + digest([]string{env["HF_ENDPOINT"], env["HF_TOKEN"]})
	}
	state := cmp.Or(os.Getenv("LOGOS_STATE_DIR"), "/app/data")
	path := filepath.Join(state, "hf_model_info_cache.json")
	c.mu.Lock()
	if c.rows == nil {
		c.rows = map[string]map[string]any{}
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(raw, &c.rows)
		}
		if c.rows == nil {
			c.rows = map[string]map[string]any{}
		}
	}
	fresh := func(row map[string]any) bool {
		ver, _ := nodeInt(row["_cache_schema_version"])
		ts, _ := finiteNumber(row["fetched_at"])
		ttl := time.Hour
		if row["source"] == "hf" {
			ttl = 24 * time.Hour
		}
		return ver == 4 && ts > 0 && time.Since(time.Unix(int64(ts), 0)) <= ttl
	}
	if r := c.rows[key]; fresh(r) {
		c.mu.Unlock()
		return r
	}
	c.mu.Unlock()
	m := fetchModelMetadata(ctx, name, source, env)
	if ctx.Err() != nil {
		return m
	}
	m["_cache_schema_version"] = 4
	m["fetched_at"] = time.Now().Unix()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, r := range c.rows {
		if !fresh(r) {
			delete(c.rows, k)
		}
	}
	c.rows[key] = m
	if err := os.MkdirAll(state, 0750); err == nil {
		if f, err := os.CreateTemp(state, ".hf-metadata-*"); err == nil {
			defer os.Remove(f.Name())
			enc := json.NewEncoder(f)
			err = enc.Encode(c.rows)
			closeErr := f.Close()
			if err == nil && closeErr == nil {
				_ = os.Rename(f.Name(), path)
			}
		}
	}
	return m
}
