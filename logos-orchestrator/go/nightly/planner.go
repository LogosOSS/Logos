package nightly

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"sort"
)

var variedKeys = []string{"max_num_seqs", "max_num_batched_tokens", "kv_cache_dtype", "enable_prefix_caching", "speculative_config"}

func tuning(limits data) data {
	c := maps.Clone(obj(limits["current"]))
	if c == nil {
		c = data{}
	}
	choices := obj(limits["nightly_vllm_choices"])
	if _, ok := choices["kv_cache_dtype"]; ok {
		switch str(c["kv_cache_dtype"]) {
		case "":
			c["kv_cache_dtype"] = "auto"
		case "fp8_e4m3":
			c["kv_cache_dtype"] = "fp8"
		}
	}
	if _, ok := choices["speculative_config"]; ok && c["speculative_config"] == nil {
		c["speculative_config"] = ""
	}
	return c
}
func intSetting(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, e := n.Int64()
		if e == nil {
			return int(i)
		}
	}
	return 0
}
func numericOptions(key string, center, base data, observed []any) []any {
	low, high := 1, 65536
	seed := []int{4, 8, 2, 16, 1, 32}
	if key == "max_num_seqs" {
		if tokens := intSetting(center["max_num_batched_tokens"]); tokens > 0 {
			high = min(high, tokens)
		}
	} else {
		low = max(1, intSetting(center["max_num_seqs"]))
		high = max(32768, 2*intSetting(base[key]), low)
		seed = []int{2048, 4096, 1024, 8192, 512, 16384}
	}
	bound := func(n int) int { return max(low, min(n, high)) }
	value := intSetting(center[key])
	if value == 0 {
		out := []any{}
		for _, n := range seed {
			out = append(out, bound(n))
		}
		return out
	}
	below, above := 0, 0
	for _, v := range observed {
		n := intSetting(v)
		if n > 0 && n < value {
			below = max(below, n)
		}
		if n > value && (above == 0 || n < above) {
			above = n
		}
	}
	smaller, larger := value/2, 2*value
	if below > 0 {
		smaller = (below + value) / 2
	}
	if above > 0 {
		larger = (above + value + 1) / 2
	}
	if above == 0 && below > 0 {
		return []any{bound(larger), bound(smaller)}
	}
	return []any{bound(smaller), bound(larger)}
}
func normalizeTrial(raw data) data {
	out := maps.Clone(raw)
	for _, k := range variedKeys[:2] {
		if n := intSetting(out[k]); n > 0 {
			out[k] = n
		}
	}
	return out
}
func candidates(current, incumbent data, attempted []data, limits, extra data) []data {
	base := data{}
	axes := []string{}
	for i, k := range variedKeys {
		if i < 2 {
			base[k] = nil
			if n := intSetting(current[k]); n > 0 {
				base[k] = n
			}
		} else {
			if _, ok := extra[k]; !ok {
				continue
			}
			base[k] = current[k]
		}
		axes = append(axes, k)
	}
	effective := func(v data) data { m := maps.Clone(base); maps.Copy(m, normalizeTrial(v)); return m }
	center := effective(incumbent)
	seen := []data{base, center}
	for _, v := range attempted {
		seen = append(seen, effective(v))
	}
	type dimension struct {
		count   int
		options []data
	}
	var dims []dimension
	for i, k := range axes {
		observed := []any{}
		for _, s := range seen {
			if reflect.DeepEqual(s[k], center[k]) {
				continue
			}
			same := true
			for _, j := range axes {
				if j != k && !reflect.DeepEqual(s[j], center[j]) {
					same = false
					break
				}
			}
			if same && !slices.ContainsFunc(observed, func(v any) bool { return reflect.DeepEqual(v, s[k]) }) {
				observed = append(observed, s[k])
			}
		}
		var values []any
		if i <= 1 {
			values = numericOptions(k, center, base, observed)
		} else {
			b, _ := json.Marshal(extra[k])
			_ = decode(b, &values)
		}
		values = append(values, base[k])
		d := dimension{count: len(observed)}
		for _, v := range values {
			trial := maps.Clone(center)
			trial[k] = v
			if slices.ContainsFunc(seen, func(s data) bool { return reflect.DeepEqual(s, trial) }) {
				continue
			}
			seen = append(seen, trial)
			overrides := data{}
			for _, a := range axes {
				if !reflect.DeepEqual(trial[a], base[a]) {
					overrides[a] = trial[a]
				}
			}
			if validateWorkerOverrides(overrides, limits, true) == nil {
				d.options = append(d.options, overrides)
			}
		}
		if len(d.options) > 0 {
			dims = append(dims, d)
		}
	}
	sort.SliceStable(dims, func(i, j int) bool { return dims[i].count < dims[j].count })
	out := []data{}
	for depth := 0; ; depth++ {
		changed := false
		for _, d := range dims {
			if depth < len(d.options) {
				out = append(out, d.options[depth])
				changed = true
				if len(out) == 12 {
					return out
				}
			}
		}
		if !changed {
			return out
		}
	}
}

// A small tail-latency increase can justify trying a midpoint on one batching axis.
// A multi-axis change cannot tell us which parameter caused the increase.
func addMidpoint(search, current, params data) {
	if len(params) != 1 {
		return
	}
	for _, key := range []string{"max_num_seqs", "max_num_batched_tokens"} {
		a, b := intSetting(current[key]), intSetting(params[key])
		lo, hi := min(a, b), max(a, b)
		if lo <= 0 || hi-lo < 2 {
			continue
		}
		values := obj(search["refinements"])
		if values == nil {
			values = data{}
			search["refinements"] = values
		}
		values[key] = lo + (hi-lo)/2
	}
}

func pendingRefinements(search data, attempted []data) data {
	values := data{}
	for k, v := range obj(search["refinements"]) {
		if !slices.ContainsFunc(attempted, func(p data) bool { return equal(p, data{k: v}) }) {
			values[k] = v
		}
	}
	return values
}

func nextRefinement(search data, attempted []data, limits data) data {
	pending := pendingRefinements(search, attempted)
	for _, key := range []string{"max_num_seqs", "max_num_batched_tokens"} {
		n := intSetting(pending[key])
		if n > 0 && n != intSetting(sub(limits, "current", key)) {
			params := data{key: n}
			if validateWorkerOverrides(params, limits, true) == nil {
				return params
			}
		}
	}
	return nil
}
