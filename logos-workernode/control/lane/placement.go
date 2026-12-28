package lane

import (
	"cmp"
	"errors"
	"fmt"
	"logos.local/worker/device"
	"logos.local/worker/settings"
	"math"
	"slices"
	"strconv"
	"strings"
)

type Resident struct {
	Devices         []int
	Share           float64
	Awake, Starting bool
}

func Indices(raw string, available []int) []int {
	raw = strings.ToLower(strings.ReplaceAll(raw, " ", ""))
	if raw == "" || raw == "all" {
		return slices.Clone(available)
	}
	var out []int
	for part := range strings.SplitSeq(raw, ",") {
		n, err := strconv.Atoi(part)
		if err == nil && n >= 0 && (available == nil || slices.Contains(available, n)) {
			out = append(out, n)
		}
	}
	return out
}
func Join(indices []int) string {
	raw := make([]string, len(indices))
	for i, n := range indices {
		raw[i] = strconv.Itoa(n)
	}
	return strings.Join(raw, ",")
}
func Estimate(c Config, profile map[string]any) float64 {
	if profile == nil {
		return 0
	}
	base, loaded := num(profile["base_residency_mb"]), num(profile["loaded_vram_mb"])
	cache, _ := settings.MemoryMB(c.Engine.KV)
	if base > 0 && profile["residency_source"] == "calibrated" {
		measured := base
		if loaded > 0 {
			measured = min(measured, loaded)
		}
		n, _ := c.GPUCount(nil)
		return VRAM(profile, measured, n, cache)
	}
	if c.Engine.KV != "" {
		// vLLM reserves the explicit cache on each GPU. Placement divides
		// the full lane footprint across those same ranks.
		if ranks, err := c.GPUCount(nil); err == nil {
			cache *= float64(ranks)
		}
		if base <= 0 && loaded > 0 {
			return max(loaded, cache)
		}
	} else if saved := num(profile["kv_budget_mb"]); saved > 0 {
		cache = saved
	} else if loaded > 0 && base > 0 {
		cache = max(0, loaded-base)
	} else {
		cache = base * .35
	}
	if base+cache > 0 {
		return base + cache
	}
	return loaded
}
func placeCombo(rows []device.Info, count int, needed, gmu float64, residents []Resident) []int {
	eligible := make([]device.Info, 0, len(rows))
	for _, r := range rows {
		if r.Free >= max(needed, gmu*r.Total) {
			eligible = append(eligible, r)
		}
	}
	slices.SortFunc(eligible, func(a, b device.Info) int { return cmp.Compare(a.Extra.Index, b.Extra.Index) })
	var best []int
	var bestScore [7]float64
	current := make([]int, 0, count)
	var visit func(int)
	visit = func(start int) {
		if len(current) < count {
			for i := start; i <= len(eligible)-(count-len(current)); i++ {
				current = append(current, i)
				visit(i + 1)
				current = current[:len(current)-1]
			}
			return
		}
		var score [7]float64
		indices := make([]int, 0, count)
		for _, i := range current {
			d := eligible[i]
			idx := d.Extra.Index
			indices = append(indices, idx)
			load := needed
			for _, r := range residents {
				if slices.Contains(r.Devices, idx) {
					if r.Share+needed <= d.Total {
						load += r.Share
					}
					if len(r.Devices) > 1 {
						score[3] = 1
					}
					if r.Awake {
						score[4]++
						score[5] += r.Share
					}
				}
			}
			if d.Total > 0 {
				score[1] += max(0, load-d.Total)
			}
			score[6] -= d.Free
		}
		for _, r := range residents {
			overlap, conflict := false, false
			for _, k := range current {
				d := eligible[k]
				if !slices.Contains(r.Devices, d.Extra.Index) {
					continue
				}
				overlap = true
				if d.Total > 0 && r.Share+needed > d.Total {
					conflict = true
				}
			}
			if conflict {
				score[0]++
			}
			if overlap && len(r.Devices) > 1 && !slices.Equal(indices, r.Devices) {
				score[2]++
			}
		}
		if best == nil || slices.Compare(score[:], bestScore[:]) < 0 {
			best, bestScore = indices, score
		}
	}
	if len(eligible) >= count {
		visit(0)
	}
	return best
}

func Place(c Config, worker settings.Config, snapshot device.Summary, profile map[string]any, residents []Resident, reserved []int) (Config, error) {
	return PlaceWithBudget(c, worker, snapshot, profile, residents, reserved, false)
}
func PlaceWithBudget(c Config, worker settings.Config, snapshot device.Summary, profile map[string]any, residents []Resident, reserved []int, nightly bool) (Config, error) {
	if !snapshot.NvidiaAvailable {
		return c, nil
	}
	count, err := c.GPUCount(worker.Engines.VLLM.Args)
	if err != nil {
		return Config{}, err
	}
	faulted := slices.Clone(snapshot.Faulted)
	available := []int{}
	for _, d := range snapshot.Devices {
		if d.Health == "faulted" {
			if !slices.Contains(faulted, d.Extra.Index) {
				faulted = append(faulted, d.Extra.Index)
			}
		} else {
			available = append(available, d.Extra.Index)
		}
	}
	busy := slices.Clone(reserved)
	for _, r := range residents {
		if r.Starting {
			busy = append(busy, r.Devices...)
		}
	}
	blocked := append(slices.Clone(faulted), busy...)
	visible, overrides := c.Engine.Env["CUDA_VISIBLE_DEVICES"]
	if len(blocked) > 0 && (overrides || cmp.Or(c.Engine.Env["CUDA_DEVICE_ORDER"], "PCI_BUS_ID") != "PCI_BUS_ID") {
		if cmp.Or(c.Engine.Env["CUDA_DEVICE_ORDER"], "PCI_BUS_ID") != "PCI_BUS_ID" || !gpuPattern.MatchString(visible) {
			return Config{}, errors.New("cannot establish that the engine excludes faulted or reserved GPUs")
		}
		for _, i := range Indices(visible, nil) {
			if slices.Contains(blocked, i) {
				return Config{}, fmt.Errorf("vLLM override selects faulted or reserved GPU %d", i)
			}
		}
		return c, nil
	}
	if c.GPUs != "" {
		for _, i := range blocked {
			if c.GPUs == "all" || slices.Contains(Indices(c.GPUs, nil), i) {
				return Config{}, fmt.Errorf("lane pins faulted or reserved GPU %d", i)
			}
		}
		return c, nil
	}
	modelPool, _ := worker.Logos.Overrides[c.Model]["gpu_devices"].(string)
	allows := Indices(worker.Worker.GPUs, available)
	if modelPool != "" {
		allows = Indices(modelPool, allows)
	}
	var rows []device.Info
	for _, d := range snapshot.Devices {
		if slices.Contains(allows, d.Extra.Index) && !slices.Contains(blocked, d.Extra.Index) {
			if nightly {
				d.Free = max(0, d.Free-512)
			}
			rows = append(rows, d)
		}
	}
	constrained := nightly || len(blocked) > 0 || modelPool != "" && modelPool != "all"
	if len(rows) < count {
		if constrained {
			return Config{}, errors.New("too few usable GPUs in this lane's selection")
		}
		return c, nil
	}
	footprint := Estimate(c, profile)
	if footprint <= 0 {
		if constrained {
			slices.SortFunc(rows, func(a, b device.Info) int {
				if n := cmp.Compare(b.Free, a.Free); n != 0 {
					return n
				}
				return cmp.Compare(a.Extra.Index, b.Extra.Index)
			})
			indices := []int{}
			for _, r := range rows[:count] {
				indices = append(indices, r.Extra.Index)
			}
			slices.Sort(indices)
			c.GPUs = Join(indices)
		}
		return c, nil
	}
	total := snapshot.Total / math.Max(1, float64(len(snapshot.Devices)))
	gmu := 0.0
	if c.Engine.KV == "" {
		gmu, _ = GMU(c, profile, total)
	}
	choice := placeCombo(rows, count, footprint/float64(count)*1.005, gmu, residents)
	if choice == nil {
		return Config{}, fmt.Errorf("no feasible GPU subset for %s (need %.0f MiB across %d GPUs)", c.Model, footprint, count)
	}
	c.GPUs = Join(choice)
	return c, nil
}
