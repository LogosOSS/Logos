import { NodeSettingsValues } from '../../../shared/models/node-config.model';

export type GpuMode = 'default' | 'all' | 'none' | 'pick';
export type Toggle = '' | 'true' | 'false';

/** What the editor holds: text per field, so empty means "not set, keep config.yml". */
export interface SettingsDraft {
  gpuMode: GpuMode;
  gpus: number[];
  args: string;
  reboot: Toggle;
  prefetch: Toggle;
  poll: string;
  score: string;
  heartbeat: string;
  reconnect: string;
  refresh: string;
  metrics: string;
  /** The engine-wide settings by key: '' is unset, a flag is 'true' or 'false'. */
  engine: Record<string, string>;
  /** The stored settings hold a list of allowed media hosts, which can be empty. An empty field then means "none", not "unset". */
  mediaListed?: boolean;
}

export type EngineGroup = 'engine' | 'diagnostics' | 'media' | 'metal';

interface EngineBase {
  key: string;
  group: EngineGroup;
  label: string;
  hint: string;
  /** Whether a new value reaches the calibration key, so the node is measured again. */
  remeasures?: boolean;
  /** A Metal worker does not use this setting, so the page hides it for one. */
  cudaOnly?: boolean;
}
export type EngineField = EngineBase &
  (
    | { kind: 'flag'; on: boolean }
    | { kind: 'fraction' }
    | { kind: 'int'; min: number; max: number }
    | { kind: 'choice'; options: readonly string[] }
    | { kind: 'subsystems' }
    | { kind: 'domains' }
  );

/** The engine-wide settings of a node, in the order the page shows them. */
export const ENGINE_FIELDS = [
  { key: 'disable_sleep_mode', group: 'engine', cudaOnly: true, kind: 'flag', on: false, remeasures: true, label: 'Disable sleep mode', hint: 'Force every lane on this node to stay awake. Logos then frees VRAM by stopping and starting lanes. Applies to the next lane start.' },
  { key: 'nccl_p2p_available', group: 'engine', cudaOnly: true, kind: 'flag', on: false, remeasures: true, label: 'GPU peer-to-peer (NVLink)', hint: 'Turn this on only when the GPUs are linked by NVLink. Off keeps peer-to-peer off for lanes on more than one GPU. Applies to the next lane start.' },
  { key: 'sharded_checkpoint_enabled', group: 'engine', cudaOnly: true, kind: 'flag', on: true, label: 'Sharded checkpoints', hint: 'Convert a model for lanes on more than one GPU, so each GPU reads only its own part. Applies to the next lane start.' },
  { key: 'sharded_checkpoint_convert_on_spawn', group: 'engine', cudaOnly: true, kind: 'flag', on: true, label: 'Convert when a lane starts', hint: 'Allow the conversion to run at lane start when none exists. Off uses only checkpoints that the calibration made.' },
  { key: 'sharded_checkpoint_min_tensor_parallel_size', group: 'engine', cudaOnly: true, kind: 'int', min: 2, max: 64, label: 'Smallest GPU count to convert', hint: 'Lanes on fewer GPUs load the full checkpoint. 2 to 64.' },
  { key: 'sharded_checkpoint_max_file_size_bytes', group: 'engine', cudaOnly: true, kind: 'int', min: 1, max: 2 ** 40, label: 'Largest shard file (bytes)', hint: 'The size limit of each file that the conversion writes. 1 to 1099511627776.' },
  { key: 'flashinfer_loglevel', group: 'diagnostics', cudaOnly: true, kind: 'int', min: 0, max: 10, label: 'FlashInfer log level', hint: '0 is off. Use 1, 3, 5 or 10 for more detail. Applies to the next lane start.' },
  { key: 'nccl_debug', group: 'diagnostics', cudaOnly: true, kind: 'choice', options: ['', 'VERSION', 'WARN', 'INFO', 'TRACE'], label: 'NCCL log level', hint: 'Debug output of the GPU communication. Empty is off. Applies to the next lane start.' },
  { key: 'nccl_debug_subsys', group: 'diagnostics', cudaOnly: true, kind: 'subsystems', label: 'NCCL subsystems', hint: 'A comma-separated list of INIT, COLL, P2P, SHM, NET, GRAPH, TUNING, ENV and ALLOC.' },
  { key: 'memory_fraction', group: 'metal', kind: 'fraction', remeasures: true, label: 'Memory share', hint: 'The share of the Metal working set that a lane may use, above 0 and up to 1. Empty lets vllm-metal choose. A change makes Logos measure every model of the node again. Applies to the next lane start.' },
  { key: 'use_paged_attention', group: 'metal', kind: 'flag', on: true, remeasures: true, label: 'Paged attention', hint: 'The paged KV cache path of vllm-metal. Models with mixed attention layers need it. A change makes Logos measure every model of the node again. Applies to the next lane start.' },
  { key: 'multimodal_mode', group: 'metal', kind: 'choice', options: ['', 'auto', 'text-only-compat', 'multimodal-native'], remeasures: true, label: 'Multimodal mode', hint: 'How vllm-metal treats models that advertise image input. Empty leaves the plugin default. A change makes Logos measure every model of the node again. Applies to the next lane start.' },
  { key: 'allowed_media_domains', group: 'media', kind: 'domains', label: 'Allowed media hosts', hint: 'One host name in each line. Requests can load images from these hosts. Empty allows embedded media only. Applies after the next worker start.' },
] as const satisfies readonly EngineField[];

const NCCL_SUBSYSTEMS = ['INIT', 'COLL', 'P2P', 'SHM', 'NET', 'GRAPH', 'TUNING', 'ENV', 'ALLOC'];
const HOST_LABEL = /^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/;
const MAX_DOMAINS = 200;

const lines = (text: string): string[] =>
  text
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '');

export const MAX_POLL_SECONDS = 300;
export const MAX_PERFORMANCE_SCORE = 10000;

/** The intervals of the connection to Logos: the draft field, the stored key and the highest value. */
export const INTERVALS = [
  { field: 'heartbeat', key: 'heartbeat_interval_seconds', max: 15 },
  { field: 'reconnect', key: 'reconnect_backoff_seconds', max: 300 },
  { field: 'refresh', key: 'status_refresh_interval_seconds', max: 300 },
  { field: 'metrics', key: 'vllm_metrics_interval_seconds', max: 300 },
] as const;
const MAX_ARGS = 200;

const intervalText = (value: number | undefined): string => (value === undefined ? '' : String(value));

function engineText(settings: NodeSettingsValues, field: EngineField): string {
  const value = (settings as Record<string, unknown>)[field.key];
  if (value === undefined) {
    return '';
  }
  return Array.isArray(value) ? value.join('\n') : String(value);
}

export function initialDraft(settings: NodeSettingsValues): SettingsDraft {
  const pool = settings.gpu_devices;
  const picked = pool !== undefined && pool !== 'all' && pool !== 'none';
  return {
    gpuMode: pool === undefined ? 'default' : picked ? 'pick' : (pool as GpuMode),
    gpus: picked ? pool.split(',').map(Number) : [],
    args: (settings.global_extra_args ?? []).join('\n'),
    reboot: settings.auto_reboot_on_stuck_gpu === undefined ? '' : (String(settings.auto_reboot_on_stuck_gpu) as Toggle),
    prefetch: settings.prefetch_missing_models === undefined ? '' : (String(settings.prefetch_missing_models) as Toggle),
    poll: settings.gpu_poll_interval === undefined ? '' : String(settings.gpu_poll_interval),
    score: settings.gpu_performance_score === undefined ? '' : String(settings.gpu_performance_score),
    heartbeat: intervalText(settings.heartbeat_interval_seconds),
    reconnect: intervalText(settings.reconnect_backoff_seconds),
    refresh: intervalText(settings.status_refresh_interval_seconds),
    metrics: intervalText(settings.vllm_metrics_interval_seconds),
    engine: Object.fromEntries(ENGINE_FIELDS.map((field) => [field.key, engineText(settings, field)])),
    mediaListed: Array.isArray((settings as Record<string, unknown>)['allowed_media_domains']),
  };
}

const argList = (text: string): string[] =>
  text
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '');

const continuesAFlag = (args: string[], i: number): boolean =>
  i > 0 && args[i - 1].startsWith('-') && !args[i - 1].includes('=');

/** Problems that stop a save, by key. */
export function draftErrors(draft: SettingsDraft): Record<string, string> {
  const errors: Record<string, string> = {};
  if (draft.gpuMode === 'pick' && draft.gpus.length === 0) {
    errors['gpu_devices'] = 'Select at least one GPU, or choose another option.';
  }
  const args = argList(draft.args);
  if (args.length > MAX_ARGS) {
    errors['global_extra_args'] = `At most ${MAX_ARGS} arguments.`;
  } else if (args.some((arg, i) => !arg.startsWith('-') && !continuesAFlag(args, i))) {
    errors['global_extra_args'] = 'Every line starts with - (or is the value of the flag above it).';
  }
  const poll = draft.poll.trim();
  if (poll !== '' && !(/^\d+$/.test(poll) && Number(poll) >= 1 && Number(poll) <= MAX_POLL_SECONDS)) {
    errors['gpu_poll_interval'] = `Use whole seconds from 1 to ${MAX_POLL_SECONDS}.`;
  }
  const score = draft.score.trim();
  if (score !== '' && !(/^\d+$/.test(score) && Number(score) >= 1 && Number(score) <= MAX_PERFORMANCE_SCORE)) {
    errors['gpu_performance_score'] = `Use a whole number from 1 to ${MAX_PERFORMANCE_SCORE}.`;
  }
  for (const { field, key, max } of INTERVALS) {
    const text = draft[field].trim();
    if (text !== '' && !(/^\d+$/.test(text) && Number(text) >= 1 && Number(text) <= max)) {
      errors[key] = `Use whole seconds from 1 to ${max}.`;
    }
  }
  for (const field of ENGINE_FIELDS) {
    const text = draft.engine[field.key].trim();
    const problem = engineProblem(field, text);
    if (problem) {
      errors[field.key] = problem;
    }
  }
  return errors;
}

function engineProblem(field: EngineField, text: string): string | null {
  if (text === '') {
    return null;
  }
  if (field.kind === 'int') {
    const ok = /^\d+$/.test(text) && Number(text) >= field.min && Number(text) <= field.max;
    return ok ? null : `Use a whole number from ${field.min} to ${field.max}.`;
  }
  if (field.kind === 'fraction') {
    const n = Number(text);
    return Number.isFinite(n) && n > 0 && n <= 1 && /^(\d+(\.\d*)?|\.\d+)$/.test(text) ? null : 'Use a number above 0 and up to 1.';
  }
  if (field.kind === 'subsystems') {
    const names = text.split(',').map((name) => name.trim().toUpperCase());
    return names.every((name) => NCCL_SUBSYSTEMS.includes(name)) ? null : `Use ${NCCL_SUBSYSTEMS.join(', ')}.`;
  }
  if (field.kind === 'domains') {
    const hosts = lines(text);
    const ok = hosts.length <= MAX_DOMAINS && hosts.every((host) => host.length <= 253 && host.split('.').every((label) => HOST_LABEL.test(label)));
    if (!ok) return 'Use host names only, without scheme, port, path or wildcard.';
    return hosts.some(isInternalHost) ? 'Use public host names, not IP addresses or local names.' : null;
  }
  return null;
}

/** A host name that points into the network of the worker: an IP address written in digits, or a local name. */
function isInternalHost(host: string): boolean {
  const last = host.toLowerCase().split('.').pop() ?? '';
  return /^\d+$/.test(last) || ['localhost', 'local', 'internal', 'lan'].includes(last);
}

/** The document to store; a field left empty is not stored. */
export function toSettings(draft: SettingsDraft): NodeSettingsValues {
  const settings: NodeSettingsValues = {};
  const args = argList(draft.args);
  if (args.length > 0) {
    settings.global_extra_args = args;
  }
  if (draft.gpuMode === 'all' || draft.gpuMode === 'none') {
    settings.gpu_devices = draft.gpuMode;
  } else if (draft.gpuMode === 'pick') {
    settings.gpu_devices = [...draft.gpus].sort((a, b) => a - b).join(',');
  }
  if (draft.reboot !== '') {
    settings.auto_reboot_on_stuck_gpu = draft.reboot === 'true';
  }
  if (draft.prefetch !== '') {
    settings.prefetch_missing_models = draft.prefetch === 'true';
  }
  if (draft.poll.trim() !== '') {
    settings.gpu_poll_interval = Number(draft.poll);
  }
  if (draft.score.trim() !== '') {
    settings.gpu_performance_score = Number(draft.score);
  }
  for (const { field, key } of INTERVALS) {
    if (draft[field].trim() !== '') {
      settings[key] = Number(draft[field]);
    }
  }
  const out = settings as Record<string, unknown>;
  for (const field of ENGINE_FIELDS) {
    const text = draft.engine[field.key].trim();
    if (text === '') {
      // A list that was stored stays stored when it is emptied: no hosts allowed, not the hosts of config.yml.
      if (field.kind === 'domains' && draft.mediaListed) {
        out[field.key] = [];
      }
      continue;
    }
    out[field.key] =
      field.kind === 'flag' ? text === 'true' : field.kind === 'int' || field.kind === 'fraction' ? Number(text) : field.kind === 'domains' ? lines(text) : text;
  }
  return settings;
}

const LABELS: Record<string, string> = {
  global_extra_args: 'Global vLLM arguments',
  gpu_devices: 'GPU pool',
  auto_reboot_on_stuck_gpu: 'Auto-reboot',
  prefetch_missing_models: 'Download missing models',
  gpu_poll_interval: 'GPU poll interval',
  gpu_performance_score: 'Performance score',
  heartbeat_interval_seconds: 'Heartbeat interval',
  reconnect_backoff_seconds: 'Reconnect delay',
  status_refresh_interval_seconds: 'Status refresh interval',
  vllm_metrics_interval_seconds: 'vLLM metrics interval',
  ...Object.fromEntries(ENGINE_FIELDS.map((field) => [field.key, field.label])),
};

/** The settings that differ between two documents, for the save bar. */
export function settingsChanges(start: NodeSettingsValues, now: NodeSettingsValues): string[] {
  const shown = (value: unknown): string =>
    value === undefined ? 'default' : Array.isArray(value) ? `${value.length} argument(s)` : String(value);
  const before = start as Record<string, unknown>;
  const after = now as Record<string, unknown>;
  return Object.keys(LABELS)
    .filter((key) => JSON.stringify(before[key]) !== JSON.stringify(after[key]))
    .map((key) => `${LABELS[key]}: ${shown(before[key])} → ${shown(after[key])}`);
}

/** Changing the global flags reaches the plan of every model, so every calibration is measured again. */
export const remeasures = (start: NodeSettingsValues, now: NodeSettingsValues): boolean =>
  JSON.stringify(start.global_extra_args) !== JSON.stringify(now.global_extra_args) ||
  ENGINE_FIELDS.some(
    (field) =>
      'remeasures' in field && JSON.stringify((start as Record<string, unknown>)[field.key]) !== JSON.stringify((now as Record<string, unknown>)[field.key]),
  );
