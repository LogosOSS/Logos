import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { servingConfiguration } from './benchmark-configuration';
import { batchingSignatureChanges, comparisonSettings } from './benchmark-isolation';

export interface TimelineSettingChange {
  label: string;
  before: string;
  after: string;
  boundary: boolean;
}

// Only these public measurement and serving settings can appear with values in the timeline.
const labels = new Map(Object.entries({
  max_model_len: 'Context limit per request', max_concurrency: 'Concurrent requests', measurement_engine: 'Measurement engine',
  kv_cache_dtype: 'KV cache dtype', kv_cache_memory: 'KV cache memory', tensor_parallel_size: 'Tensor parallel size',
  pipeline_parallel_size: 'Pipeline parallel size', dtype: 'Data type', quantization: 'Quantization',
  attention_backend: 'Attention backend', gpu_memory_utilization: 'GPU memory utilization', gpu_devices: 'GPU devices',
  enforce_eager: 'Eager execution', disable_custom_all_reduce: 'Disable custom all-reduce',
  profile: 'Profile', worker_count: 'Worker count', max_output_tokens: 'Max output tokens', seed: 'Seed',
  sample_size: 'Sample size', streaming: 'Streaming', request_format: 'Request format',
  max_num_seqs: 'Max sequences', max_num_batched_tokens: 'Max batched tokens',
  enable_prefix_caching: 'Prefix caching', speculative_config: 'Speculative decoding',
}));

export function measurementEngine(run: ModelProviderBenchmark): string {
  const tool = run.configuration['tool'];
  if (tool === 'logos-replay') return 'Legacy replay';
  return tool == null || tool === 'guidellm' ? 'GuideLLM' : 'Other engine';
}

function recordedSettings(run: ModelProviderBenchmark): Record<string, string> {
  const settings = comparisonSettings(run);
  if (run.configuration['tool'] != null) settings['measurement_engine'] = measurementEngine(run);
  const devices = servingConfiguration(run.configuration)['gpu_devices'];
  if (Array.isArray(devices) && devices.length && devices.every(Number.isSafeInteger)) settings['gpu_devices'] = devices.join(', ');
  return settings;
}

function displayValue(key: string, value: string | undefined, locale: string): string {
  if (value === undefined) return 'Not recorded';
  if (key === 'max_model_len' || key === 'max_num_seqs' || key === 'max_num_batched_tokens') {
    if (value === '0' && key !== 'max_num_batched_tokens') return 'Auto';
    const number = Number(value);
    if (Number.isSafeInteger(number) && number >= 0) {
      return number.toLocaleString(locale) + (key === 'max_model_len' ? ' tokens' : '');
    }
  }
  // Unknown structured values, command lines and arbitrary launch extras do not belong in display text.
  return /^[\w .,%()·-]{1,64}$/.test(value) ? value : 'Custom';
}

function signatureField([section, field, nested]: string[]): string {
  if (section === 'serving' || section === 'settings') {
    if (field === 'kv_cache_memory_bytes') return 'kv_cache_memory';
    if (field === 'hf_overrides') return 'Model overrides';
    return labels.has(field) ? field : section === 'serving' ? 'Other serving settings' : 'Other benchmark settings';
  }
  if (section === 'engine') return 'measurement_engine';
  if (section === 'benchmark' && field === 'profile' && nested === 'kind') return 'profile';
  if (section === 'benchmark' && field === 'strategy' && nested === 'max_concurrency') return 'max_concurrency';
  if (section === 'speculative') return 'speculative_config';
  if (section === 'hfOverrides') return 'Model overrides';
  if (section === 'seed' && field === 'value') return 'seed';
  if (section === 'body' && field === 'max_tokens') return 'max_output_tokens';
  if (section === 'loader' && field === 'num_workers') return 'worker_count';
  return 'Other benchmark settings';
}

export function timelineSettingChanges(previous: ModelProviderBenchmark, current: ModelProviderBenchmark,
  previousSignature: string, currentSignature: string, locale: string) {
  const before = recordedSettings(previous), after = recordedSettings(current);
  const boundary = new Map<string, { beforeRecorded: boolean; afterRecorded: boolean }>();
  for (const difference of batchingSignatureChanges(previousSignature, currentSignature)) {
    const key = signatureField(difference.path);
    const seen = boundary.get(key);
    boundary.set(key, { beforeRecorded: !!seen?.beforeRecorded || difference.beforeRecorded,
      afterRecorded: !!seen?.afterRecorded || difference.afterRecorded });
  }

  const changes: TimelineSettingChange[] = [];
  for (const [key, label] of labels) {
    if (before[key] === after[key]) continue;
    const from = displayValue(key, before[key], locale), to = displayValue(key, after[key], locale);
    if (from === to) continue;
    changes.push({ label, before: from, after: to, boundary: boundary.delete(key) });
  }
  // The grouping also compares opaque fields. Describe the recorded difference without leaking their content.
  for (const [key, { beforeRecorded, afterRecorded }] of boundary) {
    changes.push({ label: labels.get(key) ?? key, before: beforeRecorded ? 'Recorded' : 'Not recorded',
      after: afterRecorded ? (beforeRecorded ? 'Different recorded value' : 'Recorded') : 'Not recorded',
      boundary: true });
  }
  changes.sort((a, b) => Number(b.boundary) - Number(a.boundary));
  const primary = changes.find(change => change.boundary);
  if (!primary) return { changes, summary: 'Comparison changed. Individual setting values are unavailable.' };
  const from = primary.after.endsWith(' tokens') ? primary.before.replace(/ tokens$/, '') : primary.before;
  const summary = `${primary.label}: ${from} → ${primary.after}`;
  return { changes, summary };
}
