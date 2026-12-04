package lane

import "strings"

// Parser names registered by vLLM, in first-match order.
var toolParsers = [][2]string{
	{"functiongemma", "functiongemma"},
	{"gemma-4", "gemma4"},
	{"gemma4", "gemma4"},
	{"xlam", "xlam"},
	{"hermes", "hermes"},
	{"llama-4", "llama4_pythonic"},
	{"llama4", "llama4_pythonic"},
	{"llama-3", "llama3_json"},
	{"llama3", "llama3_json"},
	{"mistral", "mistral"},
	{"mixtral", "mistral"},
	{"deepseek-v3.2", "deepseek_v32"},
	{"deepseek-v3.1", "deepseek_v31"},
	{"deepseek", "deepseek_v3"},
	{"granite-20b-functioncalling", "granite-20b-fc"},
	{"granite-20b-fc", "granite-20b-fc"},
	{"granite-4", "granite4"},
	{"granite4", "granite4"},
	{"granite", "granite"},
	{"glm-4.7", "glm47"},
	{"glm47", "glm47"},
	{"glm-4", "glm45"},
	{"glm4", "glm45"},
	{"internlm", "internlm"},
	{"jamba", "jamba"},
	{"qwen3-coder", "qwen3_coder"},
	{"qwen3_coder", "qwen3_coder"},
	{"qwen3.", "qwen3_coder"},
	{"qwen4", "qwen4"},
	{"qwen3-", "hermes"},
	{"qwen3_", "hermes"},
	{"qwen", "hermes"},
	{"minimax-m2", "minimax_m2"},
	{"minimax_m2", "minimax_m2"},
	{"minimax", "minimax"},
	{"phi-4-mini", "phi4_mini_json"},
	{"phi4mini", "phi4_mini_json"},
	{"olmo-3", "olmo3"},
	{"olmo3", "olmo3"},
	{"hunyuan-a13b", "hunyuan_a13b"},
	{"hunyuan_a13b", "hunyuan_a13b"},
	{"hunyuan", "hunyuan_a13b"},
	{"ernie-4.5", "ernie45"},
	{"ernie45", "ernie45"},
	{"ernie", "ernie45"},
	{"kimi-k2", "kimi_k2"},
	{"kimi_k2", "kimi_k2"},
	{"kimi", "kimi_k2"},
	{"seed-oss", "seed_oss"},
	{"seed_oss", "seed_oss"},
	{"step-3.5", "step3p5"},
	{"step3p5", "step3p5"},
	{"step-3", "step3"},
	{"step3", "step3"},
	{"gigachat", "gigachat3"},
	{"longcat", "longcat"},
	{"mimo", "mimo"},
	{"gpt-oss", "openai"},
}
var reasoningParsers = [][2]string{
	{"gemma-4", "gemma4"},
	{"gpt-oss", "openai_gptoss"},
	{"qwen3.", "qwen3"},
	{"qwen4", "qwen4"},
}

func parser(model string, rules [][2]string, fallback string) string {
	model = strings.ToLower(model)
	for _, r := range rules {
		if strings.Contains(model, r[0]) {
			return r[1]
		}
	}
	return fallback
}
