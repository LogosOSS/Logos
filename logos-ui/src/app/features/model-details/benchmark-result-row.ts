import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { formatBenchmarkIssue } from '../../shared/utils/benchmark-duration';
import { RESPONSE_TIME_POLICY } from '../../shared/models/node-config.model';
import { comparisonValue } from './benchmark-comparison';
import { speculativeDecodingLabel } from './benchmark-configuration';

export interface NightlyParameterChange {
  parameter: string;
  before: unknown;
  after: unknown;
}

const labels = new Map([
  ['max_num_seqs', 'Sequences'],
  ['max_num_batched_tokens', 'Batch tokens'],
  ['kv_cache_dtype', 'KV cache dtype'],
  ['enable_prefix_caching', 'Prefix caching'],
  ['speculative_config', 'Speculative decoding'],
]);

function parameterValue(parameter: string, value: unknown): string {
  if (parameter === 'speculative_config') return speculativeDecodingLabel(value ?? '');
  if (parameter === 'enable_prefix_caching') return value === true ? 'Enabled' : value === false ? 'Disabled' : 'Not reported';
  if (parameter === 'kv_cache_dtype' && value === 'fp8_e4m3') return 'fp8';
  if (parameter === 'max_num_batched_tokens' && value == null) return 'Not reported';
  if (value == null || value === '' || value === 'auto' || (parameter === 'max_num_seqs' && value === 0)) return 'Auto';
  return typeof value === 'object' ? JSON.stringify(value) : String(value);
}

export function displayParameterChange({ parameter, before, after }: NightlyParameterChange) {
  return { parameter, label: labels.get(parameter) ?? parameter,
    before: parameterValue(parameter, before), after: parameterValue(parameter, after) };
}

export interface SavedNightlyComparison {
  selection_policy?: string;
  length_mismatches?: number;
  baseline_id?: number;
  eligible_for_selection?: boolean;
  selection_issues?: string[];
  selection_source?: string;
  confirms_benchmark_id?: number;
  parameters?: Record<string, unknown>;
  original?: Record<string, unknown>;
  p95_recheck?: {
    status: 'started' | 'partial' | 'completed';
    repeat_baseline?: { median_latency_ms?: number; p95_latency_ms?: number };
    repeat_candidate?: { median_latency_ms?: number; p95_latency_ms?: number };
    baseline_median_spread_ms?: number;
    baseline_p95_spread_ms?: number;
    repeat_passed?: boolean | null;
    repeat_issues?: string[];
    reason?: string;
  };
}

export function recordedNightlyChanges(run: ModelProviderBenchmark) {
  const nightly = run.configuration['nightly'] as SavedNightlyComparison | undefined;
  return Object.entries(nightly?.parameters ?? {}).map(([parameter, after]) =>
    displayParameterChange({ parameter, before: nightly?.original?.[parameter], after }))
    .filter(change => change.before !== change.after);
}

/** Recorded end-to-end duration, in milliseconds, for the current and legacy metric formats. */
function responseTimeMs(run: ModelProviderBenchmark | undefined, percentile: 'p50' | 'p95'): number | null {
  if (!run || !(run.metrics.request_totals?.successful > 0)) return null;
  const milliseconds = run.metrics.request_latency_ms?.successful?.percentiles?.[percentile];
  const seconds = run.metrics.request_latency?.successful?.percentiles?.[percentile];
  const value = milliseconds ?? (seconds == null ? null : seconds * 1000);
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? value : null;
}

function relativeChange(before: number | null, after: number | null): number | null {
  return before !== null && before > 0 && after !== null ? (after / before - 1) * 100 : null;
}

/** Use the captured same-round baseline, including its zero-change measurement. */
export function benchmarkResultRow(run: ModelProviderBenchmark, runs: readonly ModelProviderBenchmark[]) {
  const nightly = run.configuration['nightly'] as SavedNightlyComparison | undefined;
  const baseline = runs.find(candidate => candidate.id === nightly?.baseline_id
    && candidate.model_provider_id === run.model_provider_id);
  const isBaseline = baseline?.id === run.id;
  const before = baseline ? comparisonValue(baseline, 'throughput') : null;
  const after = comparisonValue(run, 'throughput');
  const measurement = run.configuration['measurement'] as { started_at?: string; ended_at?: string } | undefined;
  const measured = measurement?.started_at ? Date.parse(measurement.started_at) : Number.NaN;
  const requested = run.configuration['requested_overrides'] as Record<string, unknown> | undefined;
  const parameterChanges = nightly ? recordedNightlyChanges(run) : [];
  const changes = nightly ? parameterChanges.map(change => `${change.label}: ${change.before} → ${change.after}`)
    : Object.entries(requested ?? {}).map(([key, value]) => `${labels.get(key) ?? key} → ${
      key === 'enable_prefix_caching' || key === 'speculative_config' ? parameterValue(key, value)
        : typeof value === 'object' ? JSON.stringify(value) : value}`);
  return { run, runId: run.id, measuredFrom: Number.isFinite(measured) ? measured : null,
    before, after, isBaseline, measurement, changes, selectionSource: nightly?.selection_source,
    recheck: nightly?.p95_recheck,
    historicalPolicy: !!nightly && !nightly.selection_policy && typeof nightly.eligible_for_selection === 'boolean',
    eligible: nightly?.eligible_for_selection,
    isNightlyTrial: !!nightly && !isBaseline,
    confirmsId: nightly?.confirms_benchmark_id,
    isConfirmation: nightly?.selection_source === 'confirmation',
    lengthWarnings: nightly?.selection_policy === RESPONSE_TIME_POLICY ? nightly.length_mismatches : undefined,
    selectionNote: nightly?.eligible_for_selection === false ? 'Not eligible for automatic adoption: ' + (nightly.selection_issues?.map(formatBenchmarkIssue).join(' · ') || 'the recorded checks failed.') : null, baselineId: nightly?.baseline_id,
    comparisonNote: isBaseline ? 'Reference measurement for this comparison'
      : baseline ? `Compared with baseline #${baseline.id}`
      : nightly?.baseline_id ? `Baseline #${nightly.baseline_id} is no longer available` : 'No comparison baseline was recorded',
    currentSettings: !nightly && requested !== undefined && Object.keys(requested).length === 0,
    kind: nightly ? (isBaseline ? 'Automatic baseline' : nightly.selection_source === 'confirmation' ? 'Automatic confirmation' : 'Automatic variant') : 'Benchmark',
    delta: relativeChange(before, after),
    metrics: [
      { label: 'Median response time', duration: true, before: responseTimeMs(baseline, 'p50'), after: responseTimeMs(run, 'p50') },
      { label: 'p95 response time', duration: true, before: responseTimeMs(baseline, 'p95'), after: responseTimeMs(run, 'p95') },
      { label: 'Output (tok/s)', duration: false, before, after },
    ].map(metric => ({ ...metric, change: relativeChange(metric.before, metric.after) })) };
}
