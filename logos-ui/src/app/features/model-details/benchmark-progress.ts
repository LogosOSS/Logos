import { benchmarkDatasetLabel, servingConfiguration, speculativeDecodingLabel } from './benchmark-configuration';
import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { comparisonValue } from './benchmark-comparison';
import { batchingSignature, comparisonSettings } from './benchmark-isolation';
import { benchmarkResultRow } from './benchmark-result-row';

function completedAt(run: ModelProviderBenchmark): number {
  const ended = (run.configuration['measurement'] as { ended_at?: string } | undefined)?.ended_at;
  return ended ? Date.parse(ended) : Number.NaN;
}

/** Record history can span worker releases; adoption still requires a fresh comparison. */
function timelineSignature(run: ModelProviderBenchmark, includeNightlyVariants = false): string | null {
  const serving = { ...servingConfiguration(run.configuration) };
  if (includeNightlyVariants) {
    if (typeof serving['enable_prefix_caching'] === 'boolean') delete serving['enable_prefix_caching'];
    if (['Off', 'N-gram · 3 draft tokens'].includes(speculativeDecodingLabel(serving['speculative_config']))) {
      delete serving['speculative_config'];
    }
  }
  return batchingSignature({ ...run, configuration: { ...run.configuration, serving, nightly: {}, metadata: {} } });
}

export function recordConfiguration(run: ModelProviderBenchmark): string {
  const settings = comparisonSettings(run);
  const values = [`Sequences ${settings['max_num_seqs'] ?? 'not recorded'}`, `batch tokens ${settings['max_num_batched_tokens'] ?? 'not recorded'}`];
  if (settings['enable_prefix_caching']) values.push(`prefix caching ${settings['enable_prefix_caching'].toLowerCase()}`);
  if (settings['speculative_config']) values.push(`speculative decoding ${settings['speculative_config']}`);
  return values.join(' · ');
}

function datasetKey(run: ModelProviderBenchmark): string {
  const workload = run.configuration['workload'] as { id?: string } | undefined;
  return JSON.stringify([run.model_provider_id, run.model_id, workload?.id ? 'saved' : 'dataset', workload?.id ?? run.dataset]);
}

function measurementEngine(run: ModelProviderBenchmark): string {
  return run.configuration['tool'] === 'logos-replay' ? 'Legacy replay' : 'GuideLLM';
}

function contextLimit(value: string | undefined, locale: string): string {
  if (value === undefined) return 'not recorded';
  if (value === '0') return 'auto';
  const tokens = Number(value);
  return Number.isSafeInteger(tokens) && tokens > 0 ? `${tokens.toLocaleString(locale)} tokens` : value;
}

function measurementChange(previous: ModelProviderBenchmark, current: ModelProviderBenchmark, locale: string): string {
  const before = comparisonSettings(previous), after = comparisonSettings(current);
  const changes = [];
  if (before['max_model_len'] !== after['max_model_len']) {
    const oldLimit = contextLimit(before['max_model_len'], locale), newLimit = contextLimit(after['max_model_len'], locale);
    const from = newLimit.endsWith(' tokens') ? oldLimit.replace(/ tokens$/, '') : oldLimit;
    changes.push(`Context limit per request: ${from} → ${newLimit}`);
  }
  if (before['max_concurrency'] !== after['max_concurrency']) {
    changes.push(`Concurrent requests: ${before['max_concurrency']} → ${after['max_concurrency']}`);
  }
  if (measurementEngine(previous) !== measurementEngine(current)) {
    changes.push(`Measurement engine: ${measurementEngine(previous)} → ${measurementEngine(current)}`);
  }
  return changes.join(' · ') || 'Benchmark settings changed';
}

/** Group the display by dataset, but validate every measurement against its own round's settings. */
export function benchmarkProgress(runs: readonly ModelProviderBenchmark[], locale = 'en-US') {
  const byId = new Map(runs.map(run => [run.id, run]));
  const signatures = new Map(runs.map(run => [run.id, timelineSignature(run, true)]));
  const groups = new Map<string, {
    runs: Map<number, ModelProviderBenchmark>;
    baselines: Map<number, ModelProviderBenchmark>;
    measuredSettings: Set<string | null>;
  }>();
  for (const run of runs) {
    const nightly = run.configuration['nightly'] as { baseline_id?: number; reference_id?: number } | undefined;
    const baseline = byId.get(nightly?.baseline_id ?? nightly?.reference_id ?? -1);
    const signature = signatures.get(run.id);
    if (!baseline || !signature || signature !== signatures.get(baseline.id)) continue;
    if (!Number.isFinite(completedAt(run)) || !Number.isFinite(completedAt(baseline))) continue;
    const before = comparisonValue(baseline, 'throughput'), after = comparisonValue(run, 'throughput');
    if (before === null || before <= 0 || after === null || after <= 0) continue;
    const key = datasetKey(run);
    const group = groups.get(key) ?? { runs: new Map(), baselines: new Map(), measuredSettings: new Set() };
    group.baselines.set(baseline.id, baseline);
    group.runs.set(baseline.id, baseline);
    group.runs.set(run.id, run);
    group.measuredSettings.add(timelineSignature(run));
    group.measuredSettings.add(timelineSignature(baseline));
    groups.set(key, group);
  }
  for (const run of runs) {
    if (run.configuration['nightly']) continue;
    const group = groups.get(datasetKey(run)), rate = comparisonValue(run, 'throughput');
    if (group?.measuredSettings.has(timelineSignature(run)) && rate !== null && rate > 0 && Number.isFinite(completedAt(run))) {
      group.runs.set(run.id, run);
    }
  }
  return [...groups.entries()].map(([key, group]) => {
    const ordered = [...group.runs.values()].sort((a, b) => completedAt(a) - completedAt(b) || a.id - b.id);
    const baselines = [...group.baselines.values()].sort((a, b) => completedAt(a) - completedAt(b) || a.id - b.id);
    const reference = baselines[baselines.length - 1];
    const matchingBaselines = new Map(baselines.map(baseline => [signatures.get(baseline.id), baseline]));
    const last = completedAt(ordered[ordered.length - 1]);
    const points = ordered.map((run, index) => {
      const previous = ordered[index - 1];
      const settingsChange = previous && signatures.get(previous.id) !== signatures.get(run.id)
        ? measurementChange(previous, run, locale) : null;
      const time = completedAt(run), rate = comparisonValue(run, 'throughput')!;
      const comparison = benchmarkResultRow(run, runs);
      return { run, time, rate, settingsChange, matchingBaseline: matchingBaselines.get(signatures.get(run.id)),
        gain: comparison.delta, baselineId: comparison.baselineId,
        isBaseline: group.baselines.has(run.id), isConfirmation: comparison.isConfirmation, selectionNote: comparison.selectionNote,
      };
    });
    const maxRate = Math.max(...points.map(point => point.rate));
    const roughStep = maxRate / 5;
    const magnitude = 10 ** Math.floor(Math.log10(roughStep));
    const step = ([1, 2, 2.5, 5, 10].find(unit => unit * magnitude >= roughStep) ?? 10) * magnitude;
    const intervals = Math.ceil(maxRate / step);
    const ticks = Array.from({ length: intervals + 1 }, (_, i) => i * step);
    const changes = points.filter(point => point.settingsChange);
    const sampleSizes = new Set(ordered.map(run => run.sample_size));
    const concurrency = new Set(ordered.map(run => comparisonSettings(run)['max_concurrency']));
    const engines = new Set(ordered.map(measurementEngine));
    const fullDataset = benchmarkDatasetLabel(reference);
    const frozen = /\s*·\s*frozen (\d{4}-\d{2}-\d{2})$/i.exec(fullDataset);
    const name = frozen ? fullDataset.slice(0, frozen.index).trim() : fullDataset;
    const pilot = /^Qwen coding pilot\s*·\s*\d+ realistic coding conversations\s*·\s*(v\d+)$/i.exec(name);
    const dataset = pilot ? `Qwen coding pilot ${pilot[1]}` : name;
    const count = sampleSizes.size === 1 ? `${reference.sample_size} ${pilot ? 'coding requests' : 'requests'} per run` : null;
    const load = concurrency.size === 1 ? `${[...concurrency][0]} concurrent` : null;
    const context = [dataset, count, load].filter(Boolean).join(' · ');
    const label = [dataset, frozen && `frozen ${frozen[1]}`, count, load, reference.provider_name, ...engines]
      .filter(Boolean).join(' · ');
    return { key, reference, points, changes, ticks, axisMax: ticks[intervals], last, context, label,
      runIds: ordered.map(run => run.id),
    };
  }).sort((a, b) => b.last - a.last);
}
