package systemone

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"logos.local/orchestrator/internal/pythonjson"
)

// The checkpoint's adapter_vllm/decision_head.json and calibration.json at
// autotrust/JEV-27B-VL ba3f0d584994b37998f235c0a3f6f1beff32ba1e.
//
//go:embed jev.json
var coefficients []byte

type profile struct {
	LaneName     string             `json:"lora_name"`
	IDs          []int              `json:"verbalizer_ids"`
	Bias         []float64          `json:"bias"`
	Slots        map[string][2]int  `json:"slots"`
	Temperatures map[string]float64 `json:"temperatures"`
}

var jev = func() profile {
	var p profile
	if err := json.Unmarshal(coefficients, &p); err != nil {
		panic(err)
	}
	return p
}()

func Recognizes(model string) bool {
	return strings.EqualFold(strings.TrimSpace(model), "autotrust/JEV-27B-VL")
}
func Adapter() string { return jev.LaneName }

type question struct {
	name, kind, prompt string
	keys               []string
	ids                []int
	legend             map[string]json.RawMessage
}
type Failure struct {
	Status  int
	Message string
	Body    map[string]any
}

func invalid(msg string) *Failure { return &Failure{Status: 422, Message: msg} }

func compile(name, state string, data json.RawMessage) (question, *Failure) {
	q := question{name: name}
	var o map[string]json.RawMessage
	if err := json.Unmarshal(data, &o); err != nil || o == nil {
		return q, invalid("A question must be an object")
	}
	_ = json.Unmarshal(o["type"], &q.kind)
	bounds, ok := jev.Slots[q.kind]
	if !ok {
		return q, invalid("Question type must be noul, choice or score")
	}
	instructions, err := text(o["instructions"], false)
	if err != nil {
		return q, invalid("Invalid question instructions")
	}
	criteria := o["criteria"]
	var lines []string
	switch q.kind {
	case "noul":
		q.keys = []string{"false", "true"}
		lines = q.keys
		if len(criteria) != 0 && string(criteria) != "null" {
			var c map[string]json.RawMessage
			if err := json.Unmarshal(criteria, &c); err != nil || c == nil {
				return q, invalid("noul criteria must be an object")
			}
			for _, k := range []string{"true", "false"} {
				if desc := c[k]; len(desc) > 0 && string(desc) != "null" {
					v, err := text(desc, false)
					if err != nil {
						return q, invalid("Invalid noul criterion")
					}
					instructions += "\n" + k + ": " + v
				}
			}
			if c["true"] != nil || c["false"] != nil {
				instructions = strings.TrimSpace(instructions)
			}
		}
	case "choice":
		c, err := pythonjson.Members(criteria)
		if err != nil {
			return q, invalid("choice criteria must be an object")
		}
		if size := len(c.Keys); size < 2 || size > bounds[1]-bounds[0] {
			return q, invalid(fmt.Sprintf("choice questions need 2-%d criteria, got %d", bounds[1]-bounds[0], size))
		}
		q.keys = c.Keys
		for i, k := range q.keys {
			line := string(rune('A'+i)) + ") " + k
			if raw := c.Values[k]; string(raw) != "null" {
				s, err := text(raw, false)
				if err != nil {
					return q, invalid("Invalid choice criterion")
				}
				line += ": " + s
			}
			lines = append(lines, line)
		}
	case "score":
		var levels []json.RawMessage
		if json.Unmarshal(criteria, &levels) != nil {
			return q, invalid("score criteria must be a list")
		}
		if size := len(levels); size < 2 || size > bounds[1]-bounds[0] {
			return q, invalid(fmt.Sprintf("score questions need 2-%d criteria, got %d", bounds[1]-bounds[0], size))
		}
		q.legend = map[string]json.RawMessage{}
		for i, level := range levels {
			k := strconv.Itoa(i)
			q.keys = append(q.keys, k)
			q.legend[k] = level
			s, err := text(level, false)
			if err != nil || string(level) == "null" {
				return q, invalid("Invalid score criterion")
			}
			instructions += "\n" + k + ": " + s
		}
		lines = q.keys
		instructions = strings.TrimSpace(instructions)
	}
	q.ids = jev.IDs[bounds[0] : bounds[0]+len(q.keys)]
	q.prompt = "[kind] " + q.kind + "\n[state] " + state + "\n[question] " + instructions + "\n[options]\n" + strings.Join(lines, "\n") + "\n[decision]:"
	return q, nil
}

func (q question) payload(model string) map[string]any {
	return map[string]any{"model": model, "prompt": q.prompt, "logprobs": len(q.ids), "allowed_token_ids": q.ids, "max_tokens": 1, "temperature": 1.0, "top_p": 1.0, "top_k": 0, "min_p": 0.0, "repetition_penalty": 1.0, "add_special_tokens": false, "return_tokens_as_token_ids": true, "stream": false}
}
func (q question) read(raw json.RawMessage) (map[string]any, int64, int64, *Failure) {
	type logprobs struct {
		Top []map[string]json.RawMessage `json:"top_logprobs"`
	}
	var result struct {
		Choices []struct{ Logprobs logprobs }
		Usage   struct {
			Input  int64 `json:"prompt_tokens"`
			Output int64 `json:"completion_tokens"`
		}
	}
	failed := &Failure{Status: 502, Message: "the decision model returned no answer logprobs"}
	if json.Unmarshal(raw, &result) != nil || len(result.Choices) == 0 || len(result.Choices[0].Logprobs.Top) == 0 {
		return nil, 0, 0, failed
	}
	scores := make(map[int]float64, len(q.ids))
	for k, v := range result.Choices[0].Logprobs.Top[0] {
		id, err := strconv.Atoi(k[strings.LastIndexByte(k, ':')+1:])
		if err != nil || id < 0 {
			continue
		}
		if string(v) == "null" {
			continue
		}
		var n float64
		var e error
		if len(v) > 1 && v[0] == '"' {
			var val json.Number
			if json.Unmarshal(v, &val) != nil {
				continue
			}
			n, e = val.Float64()
		} else {
			n, e = strconv.ParseFloat(string(v), 64)
		}
		if e == nil && !math.IsNaN(n) && !math.IsInf(n, 0) {
			scores[id] = n
		}
	}
	found := false
	best := 0
	values := make([]float64, len(q.ids))
	start := jev.Slots[q.kind][0]
	for i, id := range q.ids {
		value, ok := scores[id]
		if !ok {
			value = -1e9
		} else {
			found = true
		}
		values[i] = (max(value, -1e9) + jev.Bias[start+i]) / jev.Temperatures[q.kind]
		if values[i] > values[best] {
			best = i
		}
	}
	if !found {
		return nil, 0, 0, failed
	}
	peak := values[best]
	sum := 0.0
	for i, v := range values {
		values[i] = math.Exp(v - peak)
		sum += values[i]
	}
	prob := map[string]float64{}
	entropy, expected := 0.0, 0.0
	for i, v := range values {
		p := v / sum
		prob[q.keys[i]] = p
		if p > 0 {
			entropy -= p * math.Log(p)
		}
		expected += float64(i) * p
	}
	out := map[string]any{"type": q.kind}
	if q.kind == "noul" {
		out["noul"] = prob["true"]
	} else {
		out["probabilities"] = prob
		out["confidence"] = max(0.0, 1.0-entropy/math.Log(float64(len(values))))
		if q.kind == "choice" {
			out["choice"] = q.keys[best]
		} else {
			out["score"] = expected
			out["legend"] = q.legend
		}
	}
	return out, result.Usage.Input, result.Usage.Output, nil
}

// Turn is a normally authorized and accounted completion for one compiled question.
type Turn func(context.Context, map[string]any) (int, json.RawMessage)

func requestTurn(ctx context.Context, payload map[string]any, turn Turn) (code int, raw json.RawMessage) {
	defer func() {
		if recover() != nil {
			code = 502
			raw = nil
		}
	}()
	return turn(ctx, payload)
}

func Answer(ctx context.Context, model string, raw []byte, turn Turn) (map[string]any, *Failure) {
	if !Recognizes(model) {
		return nil, &Failure{Status: 400, Message: "Model has no decision profile"}
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc["state"] == nil {
		return nil, invalid("Field required: state")
	}
	state, e := text(doc["state"], true)
	if e != nil {
		return nil, invalid("Invalid state")
	}
	qs, e := pythonjson.Members(doc["questions"])
	if e != nil || len(qs.Keys) < 1 || len(qs.Keys) > 32 {
		return nil, invalid("questions must contain between 1 and 32 entries")
	}
	compiled := make([]question, 0, len(qs.Keys))
	for _, k := range qs.Keys {
		q, f := compile(k, state, qs.Values[k])
		if f != nil {
			return nil, f
		}
		compiled = append(compiled, q)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	answers := map[string]any{}
	var failure *Failure
	var in, out int64
	answerQuestion := func(q question) {
		code, b := requestTurn(cctx, q.payload(model), turn)
		var f *Failure
		var answer map[string]any
		var i, o int64
		if code == 200 {
			answer, i, o, f = q.read(b)
		} else {
			f = &Failure{Status: code, Message: "the decision model request failed"}
			_ = json.Unmarshal(b, &f.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		if f != nil {
			if failure == nil {
				failure = f
				cancel()
			}
			return
		}
		answers[q.name] = answer
		in += i
		out += o
	}
	for _, q := range compiled[:len(compiled)-1] {
		wg.Go(func() { answerQuestion(q) })
	}
	answerQuestion(compiled[len(compiled)-1])
	wg.Wait()
	if failure != nil {
		return nil, failure
	}
	return map[string]any{"model": model, "answers": answers, "usage": map[string]int64{"input_tokens": in, "output_tokens": out}}, nil
}
