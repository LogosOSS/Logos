import { canonicalJson } from '../../../shared/utils/canonical-json';
import { NodeConfigEntry, NodeDeploymentReplica } from '../../../shared/models/node-config.model';
import { servingConfigurationItems } from '../../model-details/benchmark-configuration';
import { entrySettings, formatGb, formatTokens, kvToGb } from './node-model-format';

const PLACEMENT = ['tensor_parallel_size', 'kv_cache_memory', 'max_model_len'];
const PERFORMANCE_SETTINGS = ['max_num_seqs', 'max_num_batched_tokens', 'kv_cache_dtype', 'enable_prefix_caching', 'speculative_config'];

const SERVING_KEYS = new Set(servingConfigurationItems({ configuration: {} }).map(item =>
  item.key === 'kv_cache_memory' ? 'kv_cache_memory_bytes' : item.key));
const BOOLEAN_KEYS = new Set(['enable_prefix_caching', 'enforce_eager', 'disable_custom_all_reduce']);
const SHORT_FLAGS: Record<string, string> = { '-tp': 'tensor_parallel_size', '-pp': 'pipeline_parallel_size', '-sc': 'speculative_config' };

/** Model-specific launch arguments follow the structured settings, in their saved order. */
function configuredSettings(entry: NodeConfigEntry | undefined) {
  const settings = entrySettings(entry);
  const args = settings['extra_args'];
  if (!Array.isArray(args)) return settings;
  for (const [index, arg] of args.entries()) {
    if (typeof arg !== 'string' || !arg.startsWith('-')) continue;
    const [flag, inline] = arg.split(/=(.*)/s, 2);
    const key = SHORT_FLAGS[flag] ?? flag.replace(/^--(?:no-)?/, '').replaceAll('-', '_');
    if (!SERVING_KEYS.has(key)) continue;
    if (BOOLEAN_KEYS.has(key)) {
      settings[key] = inline === undefined ? !flag.startsWith('--no-') : inline !== 'false';
    } else {
      const value = inline ?? args[index + 1];
      if (typeof value === 'string' && !value.startsWith('--')) settings[key] = value;
    }
  }
  return settings;
}

/** Use the same public serving fields and value formatting as Performance. */
function servingValues(settings: Record<string, unknown>, lane?: NodeDeploymentReplica) {
  const items = servingConfigurationItems({ configuration: { serving: settings } });
  const values = new Map<string, { label: string; value: string | null }>();
  for (const item of items) {
    let label = item.label;
    let value = item.captured ? item.value : null;
    switch (item.key) {
      case 'kv_cache_memory': {
        label = 'KV cache per GPU';
        const gb = kvToGb(value);
        if (gb !== null && Number.isInteger(gb * 10)) value = formatGb(gb);
        else if (gb !== null && Number.isInteger(gb * 1024)) value = `${gb * 1024} MB`;
        break;
      }
      case 'max_model_len':
        label = 'Max. context length';
        if (Number(value) > 0) value = `${formatTokens(value)} tokens`;
        break;
      case 'kv_cache_dtype':
        if (lane?.resolved_kv_cache_dtype) value = lane.resolved_kv_cache_dtype;
        break;
      case 'speculative_config':
        // Custom telemetry only signals that speculation is enabled, without the settings used.
        if (lane && settings['speculative_config'] === 'custom') value = null;
        break;
    }
    if (value === 'auto' || (value === '0' && ['max_model_len', 'max_num_seqs'].includes(item.key))) value = 'Automatic';
    values.set(item.key, { label, value: lane && value === 'Automatic' ? null : value });
  }
  const devices = settings['gpu_devices'];
  const deviceList = String(devices ?? '').split(',').map(id => id.trim()).filter(Boolean).join(', ');
  values.set('gpu_devices', { label: 'GPU devices', value: deviceList === 'all' ? 'Automatic' : deviceList || null });
  return values;
}

/** Missing configured values delegate to the worker. An absent field in a lane report is unknown. */
export function servingComparison(entry: NodeConfigEntry | undefined, replicas: NodeDeploymentReplica[]) {
  const configured = servingValues(configuredSettings(entry));
  const reports = replicas.map(lane => servingValues(lane.configuration, lane));
  const primary = reports.length ? [...PLACEMENT, ...PERFORMANCE_SETTINGS] : PLACEMENT;
  const keys = [...new Set([...primary, ...configured.keys()])];
  return keys.flatMap(key => {
    const field = configured.get(key)!;
    const reported = reports.map(report => report.get(key)!.value);
    if (!primary.includes(key) && field.value === null && reported.every(value => value === null)) return [];
    return [{ key, label: field.label, configured: field.value ?? 'Automatic', reported }];
  });
}

interface LaneValue {
  key: string;
  label: string;
  configured: string;
  reported: string | null;
}

function agreesWithConfiguration(row: LaneValue, reported: string): boolean {
  switch (row.key) {
    case 'gpu_devices': {
      // The configured devices are an allowlist; a lane may use a subset.
      const allowed = row.configured.split(', ');
      return reported.split(', ').every(id => allowed.includes(id));
    }
    case 'hf_overrides':
      try {
        return canonicalJson(JSON.parse(row.configured)) === canonicalJson(JSON.parse(reported));
      } catch {
        return row.configured === reported;
      }
    case 'kv_cache_memory':
      return row.configured === reported || (kvToGb(reported) !== null && kvToGb(reported) === kvToGb(row.configured));
    case 'gpu_memory_utilization':
      return Number.parseFloat(row.configured) === Number.parseFloat(reported);
    case 'dtype': {
      const aliases: Record<string, string> = { half: 'float16', float: 'float32' };
      return (aliases[row.configured] ?? row.configured) === (aliases[reported] ?? reported);
    }
    case 'kv_cache_dtype':
      return row.configured.replace(/^fp8_e4m3$/, 'fp8') === reported.replace(/^fp8_e4m3$/, 'fp8');
    default:
      return row.configured === reported;
  }
}

export function laneReport(rows: ReturnType<typeof servingComparison>, index: number) {
  const differences: LaneValue[] = [];
  const other: LaneValue[] = [];
  const missing: LaneValue[] = [];
  const resolutions: LaneValue[] = [];
  for (const field of rows) {
    const reported = field.reported[index];
    const row = { key: field.key, label: field.label, configured: field.configured, reported };
    if (reported === null) {
      missing.push(row);
    } else if (row.configured === 'Automatic') {
      // Keep the effective cache precision visible even in the compact view.
      (row.key === 'kv_cache_dtype' ? resolutions : other).push(row);
    } else if (agreesWithConfiguration(row, reported)) {
      other.push(row);
    } else {
      differences.push(row);
    }
  }
  return { differences, resolutions, other, missing };
}

/** Values shown in the closed row of a lane, in the order they drop out when the row gets narrow. */
const LANE_SUMMARY: { key: string; text: (value: string) => string }[] = [
  { key: 'tensor_parallel_size', text: value => `TP ${value}` },
  { key: 'kv_cache_memory', text: value => value },
  { key: 'max_model_len', text: value => value.replace(/ tokens$/, '') },
  { key: 'max_num_seqs', text: value => `${value} req` },
];

/** One running lane for display: its GPUs, whether it matches the configuration, and every reported value. */
export function laneView(rows: ReturnType<typeof servingComparison>, index: number, lane: Pick<NodeDeploymentReplica, 'lane_id' | 'occupied_gpu_devices'>) {
  const report = laneReport(rows, index);
  const differing = new Set(report.differences.map(row => row.key));
  const values = rows.flatMap(row => {
    const reported = row.reported[index];
    return reported === null ? [] : [{ key: row.key, label: row.label, reported, configured: row.configured, differs: differing.has(row.key) }];
  });
  const occupied = lane.occupied_gpu_devices?.split(',').map(id => id.trim()).filter(Boolean).join(', ');
  const devices = occupied || values.find(row => row.key === 'gpu_devices')?.reported;
  const name = lane.lane_id ?? `Replica ${index + 1}`;
  const summary = LANE_SUMMARY.flatMap(({ key, text }) => {
    const value = values.find(row => row.key === key);
    return value ? [{ key, text: text(value.reported), differs: value.differs }] : [];
  });
  return {
    title: devices ? `${devices.includes(',') ? 'GPUs' : 'GPU'} ${devices}` : name,
    id: devices ? lane.lane_id : null,
    differs: report.differences.length > 0,
    summary,
    values,
    missing: report.missing,
  };
}

export function liveLaneMessage(status: string): string {
  switch (status) {
    case 'active': return '';
    case 'configured':
    case 'no_lane': return 'No active lane';
    case 'offline': return 'The worker is offline. Current lane settings are unavailable.';
    case 'waiting': return 'Waiting for the worker to report its lanes.';
    case 'stale': return 'The last lane report has expired.';
    default: return 'No lane is currently confirmed to be serving this model.';
  }
}
