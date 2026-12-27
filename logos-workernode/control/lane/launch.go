package lane

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"logos.local/worker/settings"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var backendSetting = regexp.MustCompile(`(^|[,\s])backend\s*=`)

func AttentionBackend(explicit string, extra []string, arch string) string {
	for i, arg := range extra {
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--attention-backend", "--attention-config.backend", "-ac.backend":
			return ""
		case "--attention-config", "-ac":
			if !inline && i+1 < len(extra) {
				value = extra[i+1]
			}
			var options map[string]any
			if json.Unmarshal([]byte(value), &options) == nil {
				if _, present := options["backend"]; present {
					return ""
				}
			} else if backendSetting.MatchString(value) {
				return ""
			}
		}
	}
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	caps := strings.Split(arch, ";")
	for _, raw := range caps {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v >= 8 {
			return ""
		}
	}
	return "TRITON_ATTN"
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case json.Number:
		n, _ := x.Float64()
		return n
	}
	return 0
}

func VRAM(profile map[string]any, measured float64, count int, cache float64) float64 {
	total := measured
	oldCount, oldCache := num(profile["tensor_parallel_size"]), num(profile["kv_budget_mb"])
	footprint, calCache := num(profile["calibrated_footprint_mb"]), num(profile["calibrated_kv_mb"])
	if footprint > 0 && calCache > 0 && math.Abs(num(profile["base_residency_mb"])-footprint) <= .5 {
		total, oldCache = footprint, calCache
		runs, _ := profile["calibrations_by_tp"].([]any)
		inferred := false
		for _, raw := range runs {
			r, _ := raw.(map[string]any)
			tp, base, kv := num(r["tp"]), num(r["base_residency_mb"]), num(r["calibrated_kv_mb"])
			if tp == float64(count) && base > 0 && kv > 0 {
				total, oldCache, oldCount = base, kv, tp
				break
			}
			if !inferred && base > 0 && math.Abs(base-footprint) <= .5 {
				oldCount = tp
				inferred = true
			}
		}
	}
	if profile["residency_source"] != "calibrated" || oldCount <= 0 || oldCache <= 0 || cache <= 0 || count <= 0 || total <= oldCount*oldCache {
		return measured
	}
	return total - oldCount*oldCache + float64(count)*cache
}

func GMU(c Config, profile map[string]any, total float64) (float64, string) {
	if c.Engine.GMU != nil {
		return *c.Engine.GMU, "configured"
	}
	count, err := c.GPUCount(nil)
	loaded := num(profile["loaded_vram_mb"])
	if err != nil || loaded <= 0 || total <= 0 || count < 1 {
		return .9, "default"
	}
	cache, _ := settings.MemoryMB(c.Engine.KV)
	return min(.95, max(.5, VRAM(profile, loaded, count, cache)/float64(count)/total)), "derived"
}

func resolveTemplate(value string) (string, error) {
	dir := cmp.Or(os.Getenv("LOGOS_CHAT_TEMPLATE_DIR"), "/opt/logos-workernode/chat-templates")
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	candidate := value
	if !filepath.IsAbs(value) {
		candidate = filepath.Join(dir, value)
	}
	path, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", errors.New("chat_template must be inside the template directory")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("chat_template must be a regular file")
	}
	return path, nil
}

type Launch struct {
	Args []string
	Env  map[string]string
}

const rustAutoEnv = "LOGOS_VLLM_RUST_AUTO"
const rustSelectionEnv = "VLLM_USE_RUST_FRONTEND"

// RustAuto is the worker-wide opt-in for vLLM's automatic HTTP server selection.
func RustAuto() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(rustAutoEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func managedRustFlag(flag string) bool {
	if !strings.HasPrefix(flag, "--") {
		return false
	}
	for _, reserved := range []string{"--config", "--uds", "--port", "--no-language-model-only", "--allowed-media-domains", "--allowed-local-media-path"} {
		if strings.HasPrefix(reserved, flag) {
			return true
		}
	}
	return false
}

// A server decision belongs to the measured tensor-parallel layout. Profiles
// from before automatic selection and unmeasured layouts retain Python.
func calibratedRust(profile map[string]any, tp int) bool {
	if !RustAuto() || profile["residency_source"] != "calibrated" {
		return false
	}
	// The effective TP can be overlaid by node configuration. The individual
	// samples retain the layout that each HTTP server actually measured.
	rows, _ := profile["calibrations_by_tp"].([]any)
	if len(rows) == 0 {
		return num(profile["tensor_parallel_size"]) == float64(tp) && profile["vllm_api_server"] == "rust"
	}
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		if num(row["tp"]) == float64(tp) {
			return row["vllm_api_server"] == "rust"
		}
	}
	return false
}

func (l Launch) Rust() bool { return l.Env[rustSelectionEnv] == "1" }

func (c Config) Launch(worker settings.Config, port int, profile map[string]any, total float64, arch, sharded string) (Launch, error) {
	vc := c.Engine
	rust := calibratedRust(profile, vc.TP)
	if rust && profile["calibration_stale"] == true {
		return Launch{}, errors.New("Rust server has a stale calibration; recalibrate before starting the lane")
	}
	binary, err := exec.LookPath(vc.Binary)
	var prefix []string
	if err == nil {
		prefix = []string{binary}
	} else {
		for _, choice := range []string{"vllm", "/opt/venv/bin/vllm", "/usr/local/bin/vllm"} {
			if b, e := exec.LookPath(choice); e == nil {
				prefix = []string{b}
				break
			}
		}
	}
	if len(prefix) == 0 {
		return Launch{}, fmt.Errorf("could not find vLLM executable %q", vc.Binary)
	}
	gmu, _ := GMU(c, profile, total)
	args := append(prefix, "serve", cmp.Or(sharded, c.Model), "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--tensor-parallel-size", strconv.Itoa(vc.TP), "--dtype", vc.Dtype)
	add := func(flag string, value any) { args = append(args, flag, fmt.Sprint(value)) }
	if sharded != "" {
		add("--load-format", "sharded_state")
		add("--served-model-name", c.Model)
	}
	add("--gpu-memory-utilization", gmu)
	maxLen := "auto"
	if vc.MaxLen > 0 {
		maxLen = strconv.Itoa(vc.MaxLen)
	} else if c.Context != 4096 {
		maxLen = strconv.Itoa(c.Context)
	}
	add("--max-model-len", maxLen)
	seq := vc.MaxSeqs
	if seq == 0 {
		seq = int(num(profile["max_num_seqs"]))
	}
	if seq > 0 {
		add("--max-num-seqs", seq)
	}
	for _, f := range [][2]string{{"--kv-cache-memory-bytes", vc.KV}, {"--kv-cache-dtype", vc.KVType}, {"--speculative-config", strings.TrimSpace(vc.Speculative)}, {"--quantization", vc.Quant}} {
		if f[1] != "" {
			add(f[0], f[1])
		}
	}
	eager := vc.Eager || !c.Flash
	if eager {
		args = append(args, "--enforce-eager")
	}
	extra := append(slices.Clone(worker.Engines.VLLM.Args), vc.Args...)
	if a := AttentionBackend(vc.Attention, extra, arch); a != "" {
		add("--attention-config.backend", a)
	}
	if vc.Prefix {
		args = append(args, "--enable-prefix-caching")
	} else {
		args = append(args, "--no-enable-prefix-caching")
	}
	if vc.TokenDetails {
		args = append(args, "--enable-prompt-tokens-details")
	}
	if vc.NoReduce {
		args = append(args, "--disable-custom-all-reduce")
	}
	if vc.Sleep {
		args = append(args, "--enable-sleep-mode")
	}
	if vc.AutoTools {
		args = append(args, "--enable-auto-tool-choice")
		add("--tool-call-parser", cmp.Or(vc.ToolParser, parser(c.Model, toolParsers, "hermes")))
	}
	if r := cmp.Or(vc.ReasoningParser, parser(c.Model, reasoningParsers, "")); r != "" && r != "none" {
		add("--reasoning-parser", r)
	}
	if !eager && vc.GraphSizes != "" {
		add("--cuda-graph-sizes", vc.GraphSizes)
	}
	if vc.Offload > 0 {
		add("--cpu-offload-gb", vc.Offload)
	}
	add("--mm-processor-cache-gb", vc.MMCache)
	root := cmp.Or(os.Getenv("LOGOS_WORKER_CACHE_ROOT"), worker.Worker.Cache, worker.Worker.Models)
	compilation := slices.ContainsFunc(vc.Args, func(s string) bool {
		return s == "--compilation-config" || strings.HasPrefix(s, "--compilation-config=") || strings.HasPrefix(s, "-cc")
	})
	if !compilation && root != "" {
		dir := filepath.Join(root, ".cache", "vllm", "lanes", strings.ReplaceAll(c.Model, "/", "__"))
		val, _ := json.Marshal(map[string]string{"cache_dir": dir})
		add("--compilation-config", string(val))
	}
	if vc.Template != "" {
		value, err := resolveTemplate(vc.Template)
		if err != nil {
			return Launch{}, err
		}
		add("--chat-template", value)
	}
	kwargs := map[string]any{}
	if strings.Contains(strings.ToLower(c.Model), "gemma-4") {
		kwargs["enable_thinking"] = true
	}
	maps.Copy(kwargs, vc.TemplateArgs)
	if len(kwargs) > 0 {
		b, err := json.Marshal(kwargs)
		if err != nil {
			return Launch{}, err
		}
		add("--default-chat-template-kwargs", string(b))
	}
	for i := 0; i < len(extra); i++ {
		flag, _, inline := strings.Cut(extra[i], "=")
		if strings.HasPrefix(flag, "-") && slices.Contains([]string{"host", "hos", "ho"}, strings.TrimLeft(flag, "-")) {
			if !inline && i+1 < len(extra) && !strings.HasPrefix(extra[i+1], "-") {
				i++
			}
			continue
		}
		flag = strings.ReplaceAll(flag, "_", "-")
		if strings.HasPrefix(flag, "--allowed-media") || strings.HasPrefix(flag, "--allowed-local-media") {
			return Launch{}, errors.New("media access flags are controlled by allowed_media_domains")
		}
		if rust && managedRustFlag(flag) {
			return Launch{}, fmt.Errorf("%s conflicts with the calibrated Rust server", flag)
		}
		args = append(args, extra[i])
	}
	domains := worker.Engines.VLLM.Domains
	if rust {
		args = append(args, "--language-model-only")
	}
	if len(domains) == 0 || rust {
		domains = []string{"logos-media-disabled.invalid"}
	}
	args = append(args, "--allowed-media-domains")
	args = append(args, domains...)
	env := c.environment(worker, root, arch)
	if rust {
		// Rust requires redirects enabled. This process serves a calibrated
		// text-only architecture and cannot fetch from any real media domain.
		env[rustSelectionEnv] = "1"
		env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] = "1"
	}
	return Launch{args, env}, nil
}

func (c Config) environment(w settings.Config, root, arch string) map[string]string {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	for _, key := range []string{"RANK", "LOCAL_RANK", "WORLD_SIZE", "LOCAL_WORLD_SIZE", "MASTER_ADDR", "MASTER_PORT", "GROUP_RANK", "ROLE_RANK", "ROLE_WORLD_SIZE"} {
		delete(env, key)
	}
	env["LOGOS_LANE_ID"] = c.LaneID()
	env["CUDA_DEVICE_ORDER"] = "PCI_BUS_ID"
	gpus := cmp.Or(c.GPUs, w.Worker.GPUs)
	switch gpus {
	case "all":
		delete(env, "CUDA_VISIBLE_DEVICES")
	case "none":
		env["CUDA_VISIBLE_DEVICES"] = ""
	case "":
	default:
		env["CUDA_VISIBLE_DEVICES"] = gpus
	}
	set := func(key, v string) {
		if _, ok := env[key]; !ok {
			env[key] = v
		}
	}
	if root != "" {
		set("HF_HOME", filepath.Join(root, ".hf_cache"))
		set("VLLM_CACHE_ROOT", filepath.Join(root, ".cache", "vllm"))
		set("TORCHINDUCTOR_CACHE_DIR", filepath.Join(root, ".cache", "torch_inductor"))
		set("FLASHINFER_WORKSPACE_BASE", root)
	}
	set("TORCHINDUCTOR_FX_GRAPH_CACHE", "1")
	if arch != "" {
		set("TORCH_CUDA_ARCH_LIST", arch)
	}
	if !w.Engines.VLLM.NCCLP2P {
		env["NCCL_P2P_DISABLE"] = "1"
	}
	if c.Engine.TP > 1 {
		set("TORCH_NCCL_ASYNC_ERROR_HANDLING", "1")
		set("NCCL_CUMEM_ENABLE", "0")
		set("NCCL_TIMEOUT", "1800")
		if w.Engines.VLLM.NCCLDebug != "" {
			env["NCCL_DEBUG"] = w.Engines.VLLM.NCCLDebug
		}
		if w.Engines.VLLM.NCCLSubsystem != "" {
			env["NCCL_DEBUG_SUBSYS"] = w.Engines.VLLM.NCCLSubsystem
		}
	}
	if w.Engines.VLLM.FlashinferLogLevel > 0 {
		env["FLASHINFER_LOGLEVEL"] = strconv.Itoa(w.Engines.VLLM.FlashinferLogLevel)
	}
	if dest := strings.TrimSpace(w.Engines.VLLM.FlashinferLogDest); dest != "" {
		env["FLASHINFER_LOGDEST"] = dest
	}
	if c.Engine.Sleep || c.Engine.DevMode {
		env["VLLM_SERVER_DEV_MODE"] = "1"
	}
	maps.Copy(env, c.Engine.Env)
	// Neither inherited settings nor model overrides can force Rust.
	delete(env, rustAutoEnv)
	env[rustSelectionEnv] = "0"
	env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] = "0"
	return env
}
