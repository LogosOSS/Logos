package lane

import (
	"math"

	"logos.local/worker/device"
)

// WithAutoTP preserves a calibrated model's topology. The size heuristic
// runs only when the model would otherwise exceed one physical GPU.
func (c Config) WithAutoTP(s device.Summary, p map[string]any) Config {
	count := len(s.Devices)
	if !c.AutoTP || count == 0 {
		return c
	}
	profileTP := int(num(p["tensor_parallel_size"]))
	if p["residency_source"] == "calibrated" && profileTP > 0 {
		c.Engine.TP = min(profileTP, count)
		return c
	}
	if c.Engine.TP > 1 || count <= 1 {
		return c
	}
	if profileTP > 1 {
		c.Engine.TP = min(profileTP, count)
		return c
	}
	usable := s.Total / float64(count) * .85
	base := num(p["base_residency_mb"])
	if usable > 0 && base > usable {
		c.Engine.TP = min(int(math.Ceil(base/usable)), count)
	}
	return c
}
