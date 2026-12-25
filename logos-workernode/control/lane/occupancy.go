package lane

import (
	"slices"
	"strconv"
	"strings"

	"logos.local/worker/device"
)

// OccupiedGPUs reports the first devices visible to the launched engine.
// Filtering a numeric selector against a partial inventory could move a
// later GPU into the first position and report the wrong device.
func (c Config) OccupiedGPUs(selector string, global []string, snapshot device.Summary) string {
	if order, ok := c.Engine.Env["CUDA_DEVICE_ORDER"]; ok && order != "PCI_BUS_ID" {
		return ""
	}
	count, err := c.GPUCount(global)
	if err != nil {
		return ""
	}
	if visible, ok := c.Engine.Env["CUDA_VISIBLE_DEVICES"]; ok {
		// CUDA accepts numeric ordinals here. The worker's "all" shorthand
		// has no such meaning inside an explicit environment override.
		selector = visible
	} else if strings.EqualFold(strings.TrimSpace(selector), "all") {
		return firstDevices(snapshot, count)
	}
	parts := strings.Split(selector, ",")
	if len(parts) < count {
		return ""
	}
	for i, part := range parts {
		id, err := strconv.ParseUint(strings.TrimSpace(part), 10, strconv.IntSize-1)
		if err != nil {
			return ""
		}
		parts[i] = strconv.FormatUint(id, 10)
	}
	return strings.Join(parts[:count], ",")
}

// Resolve "all" only when every GPU in PCI order can be accounted for.
func firstDevices(snapshot device.Summary, count int) string {
	if snapshot.Mode != "nvidia" || snapshot.Degraded != "" || len(snapshot.Faults) > 0 || len(snapshot.Faulted) > 0 || len(snapshot.Devices) < count {
		return ""
	}
	ids := make([]int, 0, len(snapshot.Devices))
	for _, d := range snapshot.Devices {
		if d.Health != "ok" {
			return ""
		}
		ids = append(ids, d.Extra.Index)
	}
	slices.Sort(ids)
	for i, id := range ids {
		if i != id {
			return ""
		}
	}
	return Join(ids[:count])
}
