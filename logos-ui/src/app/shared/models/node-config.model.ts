import { benchmarkDurationPair, formatBenchmarkDuration } from '../utils/benchmark-duration';

/** The stored model list of a logosnode and what Logos knows about each model. */

export interface NodeConfigEntry {
  model_name: string;
  capability: Record<string, unknown>;
  overrides: Record<string, unknown>;
}

export interface NodeConfig {
  provider_id: number;
  revision: number;
  yaml_imported: boolean;
  entries: NodeConfigEntry[];
}

export type CalibrationStatus = 'calibrated' | 'not_calibrated' | 'unsupported' | 'outdated';

export interface CalibrationPair {
  kv_mb: number | null;
  max_model_len: number | null;
  measured: boolean;
  parallelity?: number | null;
}

/** One calibrated tensor-parallel size of a model; today a model has one. */
export interface CalibrationResult {
  tp: number;
  active: boolean;
  base_residency_mb: number | null;
  loaded_vram_mb: number | null;
  /** The KV cache for each GPU that base_residency_mb includes; unknown for older calibrations. */
  measured_kv_mb?: number | null;
  kv_min_mb: number | null;
  kv_max_mb: number | null;
  pairs: CalibrationPair[];
  cold_load_time_s: number | null;
  wake_from_sleep_time_s: number | null;
  enforce_eager: boolean | null;
}

export interface CalibrationInsight {
  status: CalibrationStatus;
  reason: string | null;
  calibrated_at?: string | null;
  stale?: boolean;
  context_limit?: number | null;
  results: CalibrationResult[];
}

export const RESPONSE_TIME_POLICY = 'end_to_end_latency_v1';

export interface BenchmarkSelectionMetrics {
  selection_policy?: string | null;
  median_latency_ms?: number | null;
  baseline_median_latency_ms?: number | null;
  p95_latency_ms?: number | null;
  baseline_p95_latency_ms?: number | null;
  throughput: number | null;
  baseline_throughput?: number | null;
}

/** Present the recorded selection metric for this policy, including earlier throughput-based runs. */
export function selectionMetric(result: BenchmarkSelectionMetrics, compare = false): string {
  if (result.selection_policy === RESPONSE_TIME_POLICY) {
    if (result.median_latency_ms == null) return 'Measurement unavailable';
    const duration = compare && result.baseline_median_latency_ms != null
      ? benchmarkDurationPair(result.baseline_median_latency_ms, result.median_latency_ms).join(' → ')
      : formatBenchmarkDuration(result.median_latency_ms);
    return `${duration} median`;
  }
  if (result.throughput == null) return 'Measurement unavailable';
  const from = compare && result.baseline_throughput != null ? `${result.baseline_throughput.toFixed(1)} → ` : '';
  return `${from}${result.throughput.toFixed(1)} tok/s`;
}

export interface BenchmarkResult extends BenchmarkSelectionMetrics {
  benchmark_id: number;
  settings: Record<string, unknown>;
  recorded_at: string | null;
  /** Mean time to first token and mean response time, in seconds, when the run measured them. */
  ttft_s?: number | null;
  latency_s?: number | null;
}

export interface BenchmarkInsight {
  best_eligible: BenchmarkResult | null;
  best_observed: BenchmarkResult | null;
  /** Serving settings of the lane that runs now. */
  current: Record<string, unknown>;
  eligible_for_comparison: boolean;
}

export interface NodeDeploymentReplica {
  lane_id: string | null;
  configuration: Record<string, unknown>;
  resolved_kv_cache_dtype?: string;
  /** The GPU indexes the lane occupies, e.g. "0,1". Older orchestrators omit it. */
  occupied_gpu_devices?: string;
}

export interface NodeModelInsight {
  model_name: string;
  /** Id of the model in the Logos catalog, when it has one. */
  model_id?: number | null;
  /** The worker announces the model. */
  reported: boolean;
  /** A stored configuration row exists. */
  row: boolean;
  source: 'ui' | 'yaml_import' | null;
  /** The row places the model: TP, KV cache and context are set. */
  configured: boolean;
  configured_kv?: string | number | null;
  configured_context?: number | string | null;
  min_context_tokens?: number;
  manual_lane_default_kv_bytes?: number | null;
  manual_lane_default_context?: number | string | null;
  /** TP, KV cache and context of that placement; null while the worker places the model itself. */
  placement?: Record<string, unknown> | null;
  /** What a lane of the model runs with now; for a model without a placement, what the worker chose. */
  running?: Record<string, unknown> | null;
  /** For a model without a placement: what the worker will choose with free GPU memory, from its calibration. */
  expected?: (Record<string, unknown> & { kv_min_mb?: number }) | null;
  /** The settings besides the placement that a lane of the model runs with now. */
  running_settings?: Record<string, unknown> | null;
  /** Current serving lanes. Older orchestrators omit this report. */
  deployment?: { status: string; replicas: NodeDeploymentReplica[] };
  calibration: CalibrationInsight;
  benchmark: BenchmarkInsight | null;
  /** The worker calibrates this model right now. */
  calibrating: boolean;
}

/** What a node does with the configuration of a model that another node shares. */
export type NodeShareState = 'shared' | 'pending' | 'available' | 'excluded';

export interface NodeShareNode {
  provider_id: number;
  name: string;
  online: boolean;
  state: NodeShareState;
  /** fits, too_few_gpus or unknown_hardware. A node of another platform is not listed. */
  status: string;
  reason: string;
  reserved: boolean;
  has_own_config: boolean;
  /** The state of the model on this node. */
  calibration: 'calibrated' | 'outdated' | 'not_calibrated';
  /** Why the last automatic attempt to give the configuration to this node failed. Empty if it did not fail. */
  last_error?: string;
}

export interface NodeShares {
  provider_id: number;
  model: string;
  /** The calibration of the model is current, so other nodes can rely on it. */
  proven: boolean;
  reason: string;
  proof: { platform: 'cuda' | 'metal' | ''; tensor_parallel_size: number; kv_cache_mb: number };
  nodes: NodeShareNode[];
}

export interface NodeShareResult {
  provider_id: number;
  ok: boolean;
  error?: string;
}

export interface NodeGpuInsight {
  index: number;
  name: string | null;
  total_mb: number | null;
  used_mb: number | null;
}

export interface NodeInsights {
  provider_id: number;
  worker: {
    online: boolean;
    /** The worker runs a calibration, of whichever model. */
    calibrating: boolean;
    supports_actions: Record<string, boolean>;
    config_revision: number;
    /** The device mode the worker reports while it is online: nvidia, metal, derived or none. */
    device_mode?: string | null;
    /** The platform of the node: the live report, else the last one Logos stored. Null until a worker reported one. */
    platform?: 'cuda' | 'metal' | null;
  };
  gpus: NodeGpuInsight[];
  models: NodeModelInsight[];
}

/** Node-wide settings an admin set; a key that is absent leaves the worker's config.yml value in force. */
export interface NodeSettingsValues {
  global_extra_args?: string[];
  gpu_devices?: string;
  auto_reboot_on_stuck_gpu?: boolean;
  prefetch_missing_models?: boolean;
  gpu_poll_interval?: number;
  gpu_performance_score?: number;
  heartbeat_interval_seconds?: number;
  reconnect_backoff_seconds?: number;
  status_refresh_interval_seconds?: number;
  vllm_metrics_interval_seconds?: number;
  disable_sleep_mode?: boolean;
  nccl_p2p_available?: boolean;
  nccl_debug?: string;
  nccl_debug_subsys?: string;
  flashinfer_loglevel?: number;
  allowed_media_domains?: string[];
  sharded_checkpoint_enabled?: boolean;
  sharded_checkpoint_convert_on_spawn?: boolean;
  sharded_checkpoint_min_tensor_parallel_size?: number;
  sharded_checkpoint_max_file_size_bytes?: number;
  memory_fraction?: number;
  use_paged_attention?: boolean;
  multimodal_mode?: string;
}

export interface NodeSettings {
  provider_id: number;
  revision: number;
  yaml_imported: boolean;
  settings: NodeSettingsValues;
}

/** The answer to saving settings: whether the worker took them and which ones need a restart. */
export interface NodeSettingsSaved {
  provider_id: number;
  settings_revision: number;
  /** False when the worker is offline or too old; it takes the settings when it connects. */
  applied?: boolean;
  /** The worker keeps them until its running calibration ends. */
  deferred?: boolean;
  restart_needed?: string[];
}
