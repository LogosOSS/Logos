import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { benchmarkConfigurationItems, servingConfigurationItems, isSavedRequestBenchmark } from './benchmark-configuration';

type NumericParameter = 'tensor_parallel_size' | 'max_concurrency' | 'max_num_seqs' | 'max_num_batched_tokens';
export type ComparisonParameter = NumericParameter | 'enable_prefix_caching' | 'speculative_config';

export function comparisonSettings(run: ModelProviderBenchmark): Record<string, string> {
  return Object.fromEntries([...benchmarkConfigurationItems(run), ...servingConfigurationItems(run)]
    .filter(item => item.captured).map(item => [item.key, item.value]));
}

export function parameterValue(run: ModelProviderBenchmark, parameter: NumericParameter): number | null;
export function parameterValue(run: ModelProviderBenchmark, parameter: ComparisonParameter): number | string | null;
export function parameterValue(run: ModelProviderBenchmark, parameter: ComparisonParameter): number | string | null {
  const setting = comparisonSettings(run)[parameter];
  if (parameter === 'enable_prefix_caching') return setting === 'Enabled' || setting === 'Disabled' ? setting : null;
  if (parameter === 'speculative_config') return setting === 'Off' || setting === 'N-gram · 3 draft tokens' ? setting : null;
  const value = Number(setting);
  return Number.isInteger(value) && value > 0 ? value : null;
}

/** Older reports without the controls needed for isolation cannot establish a baseline. */
export function canCompare(run: ModelProviderBenchmark): boolean {
  const settings = comparisonSettings(run);
  const totals = run.metrics.request_totals;
  const complete = run.sample_size > 0 && totals?.successful === run.sample_size && totals.total === run.sample_size
    && totals.errored === 0 && totals.incomplete === 0;
  if (isSavedRequestBenchmark(run)) {
    const workload = record(run.configuration['workload']);
    return complete && typeof workload['id'] === 'string' && workload['request_count'] === run.sample_size
      && parameterValue(run, 'max_concurrency') !== null;
  }
  return complete && ['dataset', 'subset', 'split', 'text_column', 'max_output_tokens', 'seed', 'pipeline_parallel_size']
      .every(key => settings[key] !== undefined)
    && parameterValue(run, 'tensor_parallel_size') !== null && parameterValue(run, 'max_concurrency') !== null
    && (settings['profile'] === 'concurrent'
      || (settings['profile'] === 'synchronous' && parameterValue(run, 'max_concurrency') === 1));
}

function canonical(value: unknown): string {
  if (Array.isArray(value)) return '[' + value.map(canonical).join(',') + ']';
  if (value !== null && typeof value === 'object') {
    return '{' + Object.entries(value).sort(([a], [b]) => a.localeCompare(b))
      .map(([key, item]) => JSON.stringify(key) + ':' + canonical(item)).join(',') + '}';
  }
  return JSON.stringify(value) ?? 'null';
}

function record(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

function signature(run: ModelProviderBenchmark, parameter: ComparisonParameter | 'batching'): string {
  const settings = comparisonSettings(run);
  if (isSavedRequestBenchmark(run)) {
    const serving = { ...record(run.configuration['serving']) };
    delete serving['command'];
    delete serving[parameter];
    if (parameter === 'batching') {
      delete serving['max_num_seqs'];
      delete serving['max_num_batched_tokens'];
    }
    const nightly = record(run.configuration['nightly']);
    return canonical({ provider: run.model_provider_id, model: run.model_id,
      workload: record(run.configuration['workload'])['id'], series: nightly['series_key'],
      engine: run.configuration['tool'], version: record(run.configuration['metadata'])['guidellm_version'],
      serving, benchmark: run.configuration['benchmark'] });
  }
  delete settings[parameter];
  if (parameter === 'batching') {
    delete settings['max_num_seqs'];
    delete settings['max_num_batched_tokens'];
  }
  delete settings['hf_overrides'];
  if (parameter === 'max_concurrency') {
    // Synchronous is the one-stream case. GuideLLM worker count is derived from load.
    delete settings['profile'];
    delete settings['worker_count'];
  }
  const spec = record(record(run.configuration['scenario'])['spec']);
  const backend = record(spec['backend']);
  const serving = record(run.configuration['serving'] ?? run.configuration['serving_configuration'] ?? run.configuration['vllm']);
  // Compare request generation options too, but not per-job URLs, credentials or report paths.
  return canonical({
    provider: run.model_provider_id, model: run.model_id, settings,
    data: spec['data'], mapper: spec['data_column_mapper'], loader: spec['data_loader'],
    body: record(backend['extras'])['body'], seed: spec['seed'],
    warmup: spec['warmup'], cooldown: spec['cooldown'], constraints: spec['constraints'],
    hfOverrides: serving['hf_overrides'],
    speculative: parameter === 'speculative_config' ? undefined : serving['speculative_config'],
  });
}

/** Compare batching trials only when the captured workload and other settings match. */
export function batchingSignature(run: ModelProviderBenchmark): string | null {
  return canCompare(run) ? signature(run, 'batching') : null;
}

/** Locate differing fields in the canonical comparison, without publishing arbitrary recorded values. */
export function batchingSignatureChanges(before: string, after: string) {
  const changes: { path: string[]; beforeRecorded: boolean; afterRecorded: boolean }[] = [];
  function compare(left: unknown, right: unknown, path: string[]) {
    if (JSON.stringify(left) === JSON.stringify(right)) return;
    // Recognized benchmark settings are at most three levels deep. Keep other payloads opaque.
    const previous = record(left), current = record(right);
    const keys = new Set([...Object.keys(previous), ...Object.keys(current)]);
    if (keys.size && path.length < 3) {
      for (const key of keys) {
        compare(Object.hasOwn(previous, key) ? previous[key] : undefined,
          Object.hasOwn(current, key) ? current[key] : undefined, [...path, key]);
      }
    } else {
      changes.push({ path, beforeRecorded: left !== undefined, afterRecorded: right !== undefined });
    }
  }
  compare(JSON.parse(before), JSON.parse(after), []);
  return changes;
}

export function isolatedRuns(runs: readonly ModelProviderBenchmark[], baseline: ModelProviderBenchmark,
  parameter: ComparisonParameter): ModelProviderBenchmark[] {
  if (!canCompare(baseline) || parameterValue(baseline, parameter) === null) return [];
  const expected = signature(baseline, parameter);
  return runs.filter(run => canCompare(run) && parameterValue(run, parameter) !== null && signature(run, parameter) === expected)
    .sort((a, b) => {
      const left = parameterValue(a, parameter)!;
      const right = parameterValue(b, parameter)!;
      const difference = typeof left === 'number' && typeof right === 'number' ? left - right
        : String(left).localeCompare(String(right));
      return difference || Date.parse(a.recorded_at) - Date.parse(b.recorded_at) || a.id - b.id;
    });
}
