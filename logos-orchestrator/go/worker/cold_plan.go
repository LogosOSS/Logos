package worker

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Both loading and waking need room for transient allocations on each GPU.
// A wake restores only the portion released during sleep.
const runtimeHeadroomPerGPUMB = 500

type coldProposal struct {
	action, model, lane string
	afterWake           string // lane whose GPUs must remain independent through dispatch
	params              map[string]any
	hostMB              float64
	belowFloor          int // nonzero only for a queued load below the preferred context
}

type coldProfile struct {
	CalibrationsByTP  []hostCalibration `json:"calibrations_by_tp"`
	OverriddenFields  []string          `json:"overridden_fields"`
	HostResidentBytes int64             `json:"host_resident_bytes"`
	ColdSeconds       float64           `json:"cold_load_time_s"`
	WakeSeconds       float64           `json:"wake_from_sleep_time_s"`
	SleepL1           *float64          `json:"sleep_l1_transient_host_ram_mb"`
	SleepL2           *float64          `json:"sleep_l2_transient_host_ram_mb"`
	HostResidual      float64           `json:"host_ram_residual_mb"`
	Source            string            `json:"residency_source"`
	Stale             bool              `json:"calibration_stale"`
	Unsupported       bool              `json:"calibration_unsupported"`
	Engine            string            `json:"engine"`
	Base              float64           `json:"base_residency_mb"`
	Loaded            float64           `json:"loaded_vram_mb"`
	Residual          float64           `json:"sleeping_residual_mb"`
	Host              float64           `json:"host_ram_mb"`
	Disk              int64             `json:"disk_size_bytes"`
	TP                int               `json:"tensor_parallel_size"`
	Eager             *bool             `json:"enforce_eager_at_calibration"`
	MinGMU            float64           `json:"min_gpu_memory_utilization_to_load"`
	GMU               float64           `json:"gpu_memory_utilization"`
	KV                float64           `json:"kv_budget_mb"`
	KVBytesPerToken   float64           `json:"kv_per_token_bytes"`
	KVHeads           int               `json:"num_key_value_heads"`
	MinKV             float64           `json:"min_kv_cache_mb"`
	MaxKV             float64           `json:"max_kv_cache_mb"`
	MaxContext        int               `json:"max_context_length"`
	ContextFloor      float64           `json:"min_context_fraction"`
	Pairs             []coldKV          `json:"kv_cache_to_max_model_len_pairs"`
}
type coldKV struct {
	MB       float64 `json:"kv_mb"`
	Context  int     `json:"max_model_len"`
	Parallel float64 `json:"parallelity"`
}
type coldDevice struct {
	Free   float64 `json:"memory_free_mb"`
	Total  float64 `json:"memory_total_mb"`
	Health string  `json:"health"`
	Extra  struct {
		Index int `json:"index"`
	} `json:"extra"`
}
type coldGPU struct {
	id             int
	headroom, free float64
}
type coldLane struct {
	VRAM         float64        `json:"effective_vram_mb"`
	Host         float64        `json:"host_ram_mb"`
	SleepEnabled bool           `json:"sleep_mode_enabled"`
	Static       bool           `json:"is_static"`
	Config       map[string]any `json:"lane_config"`
	laneTelemetry
	GPUs      string `json:"gpu_devices"`
	Effective string `json:"effective_gpu_devices"`
	Occupied  string `json:"occupied_gpu_devices"`
}

func reservedEngineLane(runtime map[string]json.RawMessage) string {
	var id string
	if raw := runtime["reserved_engine_lane_id"]; len(raw) != 0 {
		_ = json.Unmarshal(raw, &id)
	}
	return id
}

type coldDevices struct {
	reservedLane string
	Devices      []coldDevice `json:"devices"`
	Mode         string       `json:"mode"`
	Telemetry    *bool        `json:"telemetry_available"`
	Free         float64      `json:"free_memory_mb"`
}

// Plan only non-disruptive actions. Other models' residents, changing GPU
// allocations and failed lanes keep their existing placement and lane IDs.
func planCold(s *session, model string) *coldProposal { return planPlacement(s, model, false) }

func planPlacement(s *session, model string, replica bool) *coldProposal {
	p := placementFor(s, model)
	if p == nil {
		return nil
	}
	return availablePlacement(s.Runtime, p.summary, p.rows, model, p.profile, p.mem, replica)
}

type placement struct {
	summary coldDevices
	rows    []coldLane
	profile coldProfile
	mem     float64
}

func placementFor(s *session, model string) *placement {
	if !s.HasStatus || s.calibrating || !slices.Contains(s.Capabilities, model) {
		return nil
	}
	var health struct {
		Healthy *bool `json:"healthy"`
	}
	var transfers []json.RawMessage
	_ = json.Unmarshal(s.Runtime["node_health"], &health)
	_ = json.Unmarshal(s.Runtime["lane_transfers"], &transfers)
	if health.Healthy != nil && !*health.Healthy || len(transfers) > 0 {
		return nil
	}
	var rows []coldLane
	if json.Unmarshal(s.Runtime["lanes"], &rows) != nil {
		return nil
	}
	var profiles map[string]coldProfile
	_ = json.Unmarshal(s.Runtime["model_profiles"], &profiles)
	profile := profiles[model]
	if profile.Source != "calibrated" || profile.Engine != "vllm" {
		return nil
	}
	// An attached engine retains the GPU even while asleep. Its bridge
	// reports no device telemetry and can only wake the original lane.
	if id := reservedEngineLane(s.Runtime); id != "" {
		if profile.Base <= 0 || profile.Stale || profile.Unsupported || len(rows) != 1 || rows[0].ID != id || rows[0].Model != model {
			return nil
		}
		return &placement{coldDevices{reservedLane: id}, rows, profile, profile.Base}
	}
	mem := profile.Base
	if profile.Loaded > 0 && (mem <= 0 || profile.Loaded < mem) {
		mem = profile.Loaded
	}
	if mem <= 0 {
		return nil
	}
	var summary coldDevices
	if json.Unmarshal(s.Runtime["devices"], &summary) != nil || summary.Mode != "nvidia" || summary.Telemetry != nil && !*summary.Telemetry || len(summary.Devices) == 0 {
		return nil
	}
	return &placement{summary, rows, profile, mem}
}

func availablePlacement(runtime map[string]json.RawMessage, summary coldDevices, rows []coldLane, model string, profile coldProfile, mem float64, replica bool) *coldProposal {
	var targets []coldLane
	for _, l := range rows {
		if l.Model == model && replica && l.Sleep != "sleeping" && !l.Cold && l.Transition == "" && (l.State == "loaded" || l.State == "running") {
			continue
		}
		if l.Model == model {
			targets = append(targets, l)
			continue
		}
		// Without a known placement or during a transition the snapshot cannot
		// prove that adding a neighbour is safe.
		if l.ID == "" || l.Model == "" || l.Transition != "" || l.State == "starting" || l.unresolvedOverride() || cmp.Or(l.Occupied, l.Effective, l.GPUs) == "" {
			return nil
		}
	}
	if len(targets) > 0 {
		return summary.wakePlan(model, targets, profile, mem)
	}
	var limit int
	_ = json.Unmarshal(runtime["max_lanes"], &limit)
	if limit > 0 && len(rows) >= limit {
		return nil
	}
	p := summary.loadPlan(runtime, rows, model, profile, mem, loadOptions{diskFallback: !replica, allowNarrow: !replica})
	return p.withFreeID(rows, replica)
}

func (summary coldDevices) wakePlan(model string, rows []coldLane, profile coldProfile, mem float64) *coldProposal {
	required := max(0.0, mem-profile.Residual)
	var best *coldLane
	for i := range rows {
		l := &rows[i]
		if l.Model != model || l.ID == "" || l.Cold || l.State == "error" || l.State == "starting" || l.Transition != "" || l.Sleep != "sleeping" || signalNumber(l.Active) > 0 {
			return nil
		}
		if summary.canWake(l, profile, required) && (best == nil || compareWakeLane(l, best) < 0) {
			best = l
		}
	}
	if best == nil {
		return nil
	}
	return &coldProposal{action: "wake_lane", model: model, lane: best.ID, params: map[string]any{"lane_id": best.ID}}
}

func (summary coldDevices) canWake(l *coldLane, profile coldProfile, required float64) bool {
	if summary.reservedLane != "" {
		return l.ID == summary.reservedLane && l.State == "sleeping"
	}
	if summary.Free < required {
		return false
	}
	ids, ok := l.gpuIDs()
	if ok && ids == nil && len(summary.Devices) == max(profile.TP, 1) {
		for _, d := range summary.Devices {
			ids = append(ids, d.Extra.Index)
		}
	}
	if !ok || len(ids) == 0 {
		return false
	}
	perGPU := required/float64(len(ids)) + runtimeHeadroomPerGPUMB
	for _, id := range ids {
		if !slices.ContainsFunc(summary.Devices, func(d coldDevice) bool {
			return d.Extra.Index == id && (d.Health == "ok" || d.Health == "") && d.Free >= perGPU
		}) {
			return false
		}
	}
	return true
}

type loadOptions struct {
	diskFallback bool
	allowNarrow  bool
}

func (summary coldDevices) loadPlan(runtime map[string]json.RawMessage, rows []coldLane, model string, profile coldProfile, mem float64, options loadOptions) *coldProposal {
	if reservedEngineLane(runtime) != "" {
		return nil
	}
	required := profile.hostFootprint(model, rows, profile.TP, options.diskFallback)
	if !hostFits(runtime, required, 0) {
		return nil
	}
	var selector string
	_ = json.Unmarshal(runtime["gpu_devices"], &selector)
	if selector == "none" {
		return nil
	}
	allowed, ok := gpuSelector(selector)
	if !ok {
		return nil
	}
	var pools map[string][]int
	_ = json.Unmarshal(runtime["restore_gpu_pool_by_model"], &pools)
	var startup map[string]struct {
		GMU float64 `json:"gpu_memory_utilization"`
	}
	_ = json.Unmarshal(runtime["startup_gmu_by_model"], &startup)
	var configured map[string]struct {
		GMU    float64         `json:"gpu_memory_utilization"`
		TP     int             `json:"tensor_parallel_size"`
		KV     json.RawMessage `json:"kv_cache_memory_bytes"`
		Window json.RawMessage `json:"max_model_len"`
	}
	_ = json.Unmarshal(runtime["configured_vllm_by_model"], &configured)
	conf := configured[model]
	tp := max(profile.TP, 1)
	if conf.TP > 0 && conf.TP != tp {
		return nil
	}
	gmu := cmp.Or(startup[model].GMU, conf.GMU, max(profile.MinGMU, profile.GMU), 0.9)
	if gmu <= 0 || gmu > 1 || summary.Free < mem {
		return nil
	}
	gpu := make([]coldGPU, 0, len(summary.Devices))
	for _, d := range summary.Devices {
		id := d.Extra.Index
		if d.Total <= 0 || d.Health != "" && d.Health != "ok" || allowed != nil && !slices.Contains(allowed, id) {
			continue
		}
		if pool, ok := pools[model]; ok && !slices.Contains(pool, id) {
			continue
		}
		headroom := d.Free - max(mem/float64(tp), gmu*d.Total) - runtimeHeadroomPerGPUMB
		if headroom >= 0 {
			gpu = append(gpu, coldGPU{id, headroom, d.Free})
		}
	}
	if len(gpu) < tp {
		return nil
	}
	slices.SortFunc(gpu, func(a, b coldGPU) int { return cmp.Or(cmp.Compare(b.headroom, a.headroom), cmp.Compare(a.id, b.id)) })
	gpu = gpu[:tp]
	ids := make([]int, tp)
	availableKV := math.Inf(1)
	// The loaded observation measures the serving footprint. Calibration may have
	// reserved an entire card, which overstates the resident model weights.
	weights := max(0.0, mem/float64(tp)-cmp.Or(profile.KV, profile.MaxKV))
	for i, d := range gpu {
		ids[i] = d.id
		availableKV = min(availableKV, d.free-weights-1024)
	}
	var pin float64
	if len(conf.KV) > 0 && string(conf.KV) != "null" {
		pin, ok = pinnedKV(conf.KV)
		if !ok {
			return nil
		}
	}
	kv, ok := profile.kvConfig(availableKV, pin)
	var belowFloor int
	windowPinned := len(conf.Window) != 0 && string(conf.Window) != "null"
	if !ok && options.allowNarrow && pin == 0 && !windowPinned && profile.ContextFloor > 0 {
		// The profile is a copy. Relax only its preference for context,
		// never an explicit KV or window size or a memory constraint.
		belowFloor = profile.minimumContext()
		profile.ContextFloor = 0
		kv, ok = profile.kvConfig(availableKV, pin)
	}
	if !ok {
		return nil
	}
	servingOptions(kv, profile, tp, model)
	slices.Sort(ids)
	devices := make([]string, tp)
	for i, id := range ids {
		devices[i] = strconv.Itoa(id)
	}
	id := "planner-" + laneIDSuffix(model)
	return &coldProposal{
		action: "add_lane", model: model, lane: id, hostMB: required, belowFloor: belowFloor,
		params: map[string]any{
			"model": model, "lane_id": id, "vllm": true,
			"gpu_devices": strings.Join(devices, ","), "vllm_config": kv,
		},
	}
}

func pinnedKV(raw json.RawMessage) (float64, bool) {
	value := strings.Trim(strings.TrimSpace(string(raw)), "\"")
	scale := 1.0 / float64(1<<20)
	if n := len(value); n > 0 {
		switch value[n-1] {
		case 'g', 'G':
			scale = 1024
			value = value[:n-1]
		case 'm', 'M':
			scale = 1
			value = value[:n-1]
		case 'k', 'K':
			scale = 1.0 / 1024
			value = value[:n-1]
		}
	}
	v, err := strconv.ParseFloat(value, 64)
	return v * scale, err == nil && v > 0 && !math.IsInf(v, 0)
}

// An unresolved launch override makes the configured GPU selector
// unreliable. Only the final reported occupancy can confirm placement.
func (l coldLane) unresolvedOverride() bool {
	if l.Occupied != "" {
		return false
	}
	config, _ := l.Config["vllm_config"].(map[string]any)
	env, _ := config["env_overrides"].(map[string]any)
	_, visible := env["CUDA_VISIBLE_DEVICES"]
	order, ordered := env["CUDA_DEVICE_ORDER"]
	return visible || ordered && order != "PCI_BUS_ID"
}

func (l coldLane) gpuIDs() ([]int, bool) {
	if l.unresolvedOverride() {
		return nil, false
	}
	return gpuSelector(cmp.Or(l.Occupied, l.Effective, l.GPUs))
}

func gpuSelector(value string) ([]int, bool) {
	value = strings.TrimSpace(value)
	switch value {
	case "", "all", "auto":
		return nil, true
	case "none":
		return []int{}, true
	}
	var ids []int
	for part := range strings.SplitSeq(value, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || id < 0 || slices.Contains(ids, id) {
			return nil, false
		}
		ids = append(ids, id)
	}
	return ids, true
}

func (p coldProfile) minimumContext() int {
	native := p.MaxContext
	for _, point := range p.Pairs {
		if point.MB > 0 {
			native = max(native, point.Context)
		}
	}
	return int(max(0., min(1., p.ContextFloor)) * float64(native))
}

// Observed budgets are per GPU. Model metadata describes all KV heads
// together, with at least one head replicated onto every rank.
func (p coldProfile) estimatedRankKV() float64 {
	if p.KV > 0 {
		return p.KV
	}
	tp := max(p.TP, 1)
	if p.KVBytesPerToken <= 0 {
		return max(0, p.Base) * 0.35 / float64(tp)
	}
	// Bound the initial estimate to four sequences of at most 8192 tokens.
	window := 8192
	if p.MaxContext > 0 {
		window = min(window, p.MaxContext)
	}
	mb := p.KVBytesPerToken * float64(window) * 4 / (1 << 20)
	if p.KVHeads > 0 && tp > 1 {
		mb *= float64(max(1, p.KVHeads/tp)) / float64(p.KVHeads)
	}
	return mb
}

func (p coldProfile) kvConfig(available, pin float64) (map[string]any, bool) {
	if pin > available {
		return nil, false
	}
	if pin > 0 {
		available = pin
	}
	result := map[string]any{}
	var best coldKV
	hasPairs := false
	floor := p.minimumContext()
	for _, k := range p.Pairs {
		if k.MB <= 0 || k.Context <= 0 {
			continue
		}
		hasPairs = true
		if k.MB > available || k.Context < floor {
			continue
		}
		if k.Context > best.Context || k.Context == best.Context && (min(k.Parallel, 2) > min(best.Parallel, 2) || min(k.Parallel, 2) == min(best.Parallel, 2) && k.MB < best.MB) {
			best = k
		}
	}
	if hasPairs && best.Context == 0 {
		return nil, false
	}
	size := best.MB
	if size == 0 {
		if p.MinKV > 0 && p.MaxKV > 0 {
			if available < p.MinKV {
				return nil, false
			}
			size = min(available, p.MaxKV)
		} else {
			size = p.estimatedRankKV()
		}
	}
	// The engine uses its configured per-rank allocation. Calibration still
	// determines which context fits, even when it used a different KV size.
	if pin > 0 {
		size = pin
	}
	if size > available || available < 0 {
		return nil, false
	}
	if size > 0 {
		bytes := int64(size * (1 << 20))
		switch {
		case bytes%(1<<30) == 0:
			result["kv_cache_memory_bytes"] = strconv.FormatInt(bytes>>30, 10) + "G"
		case bytes%(1<<20) == 0:
			result["kv_cache_memory_bytes"] = strconv.FormatInt(bytes>>20, 10) + "M"
		default:
			result["kv_cache_memory_bytes"] = strconv.FormatInt(bytes, 10)
		}
	}
	if best.Context > 0 {
		result["max_model_len"] = best.Context
	}
	return result, true
}

func laneIDSuffix(model string) string {
	return strings.NewReplacer("/", "_", ":", "_", " ", "_").Replace(model)
}

// Lane IDs share a worker-wide namespace. Even failed handles and
// differently named models can occupy the next suffix. A non-planner
// primary counts as copy one for automatic scaling. Numbered replicas
// alone leave their departed primary's ID available for reuse.
func (p *coldProposal) withFreeID(rows []coldLane, replica bool) *coldProposal {
	if p == nil {
		return nil
	}
	base := p.lane
	taken := make(map[string]bool, len(rows))
	for _, l := range rows {
		taken[l.ID] = true
		if replica && l.Model == p.model && !strings.HasPrefix(l.ID, base+"-") {
			taken[base] = true
		}
	}
	for i := 2; taken[p.lane]; i++ {
		p.lane = base + "-" + strconv.Itoa(i)
	}
	p.params["lane_id"] = p.lane
	return p
}
