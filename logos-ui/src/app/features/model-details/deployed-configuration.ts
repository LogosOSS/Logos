import { ChangeDetectionStrategy, Component, computed, effect, inject, input, OnDestroy, signal } from '@angular/core';
import { DatePipe, DecimalPipe } from '@angular/common';
import { RouterLink } from '@angular/router';
import { HttpClient } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { BenchmarkSelectionMetrics, selectionMetric } from '../../shared/models/node-config.model';
import { NightlyStatus } from './nightly-benchmarks';
import { benchmarkDatasetLabel, servingConfigurationItems } from './benchmark-configuration';
import {
  benchmarkResultRow, displayParameterChange, NightlyParameterChange,
} from './benchmark-result-row';
import { benchmarkProgress, recordConfiguration } from './benchmark-progress';
import { comparisonValue } from './benchmark-comparison';

interface AnswerLengthChange {
  request_number: number;
  baseline_tokens: number;
  trial_tokens: number;
  change_percent: number | null;
}

interface SelectionComparison extends BenchmarkSelectionMetrics {
  benchmark_id: number;
  baseline_id: number | null;
  issues: string[];
  length_mismatches?: number;
  length_changes?: AnswerLengthChange[];
}

type AnswerLengthDetails = AnswerLengthChange[] | 'loading' | 'error';
interface DeploymentStatus extends NightlyStatus {
  deployment?: DeploymentSnapshot;
  selection?: { best_observed: SelectionComparison | null; best_eligible: SelectionComparison | null; comparisons: SelectionComparison[] };
  active_trial?: { baseline_id: number | null; changes: NightlyParameterChange[] } | null;
}

export interface DeploymentSnapshot {
  available: boolean;
  status?: string;
  active_replicas?: number;
  mixed_configuration?: boolean;
  configured_settings?: Record<string, unknown>;
  replicas?: { lane_id: string | null; configuration: Record<string, unknown> }[];
  observed_at?: string | null;
  lane_state?: string;
  maintenance: boolean;
  series_key?: string | null;
  configuration: Record<string, unknown>;
}

const NIGHTLY_SETTINGS = ['max_num_seqs', 'max_num_batched_tokens', 'kv_cache_dtype', 'enable_prefix_caching', 'speculative_config'];

function reportedSettings(configuration: Record<string, unknown>, laneId?: string | null) {
  const parameters = servingConfigurationItems({ configuration: { serving: configuration } });
  const primary = NIGHTLY_SETTINGS.map(key => parameters.find(item => item.key === key)!)
    .map(item => item.key === 'max_num_seqs' && item.value === '0' ? { ...item, value: 'Auto' } : item);
  const additional = parameters.filter(item => item.captured && !NIGHTLY_SETTINGS.includes(item.key));
  const rawSpeculation = configuration['speculative_config'];
  if (typeof rawSpeculation === 'string' && rawSpeculation.startsWith('{')) {
    additional.push({ key: 'speculative_config_json', label: 'Speculative decoding configuration', value: rawSpeculation, captured: true });
  }
  const devices = configuration['gpu_devices'];
  if (Array.isArray(devices) && devices.length) {
    additional.push({ key: 'gpu_devices', label: 'GPU devices', value: devices.join(', '), captured: true });
  }
  return { laneId, primary, additional };
}

function canonical(value: unknown): string {
  if (Array.isArray(value)) return JSON.stringify(value.map(canonical));
  if (value !== null && typeof value === 'object') return JSON.stringify(Object.entries(value)
    .filter(([key, item]) => key !== 'command' && item != null).sort(([a], [b]) => a.localeCompare(b))
    .map(([key, item]) => [key, canonical(item)]));
  return JSON.stringify(value);
}

/** A recorded winner alone does not establish what the worker serves now. */
export function deployedMeasurement(deployment: DeploymentSnapshot | undefined, runs: readonly ModelProviderBenchmark[], sameEnvironment = true) {
  if (!deployment?.available || deployment.maintenance || deployment.mixed_configuration || (sameEnvironment && !deployment.series_key)) return null;
  if (reportedSettings(deployment.configuration).primary.some(item => !item.captured || item.value === 'Custom')) return null;
  const current = canonical(deployment.configuration);
  return [...runs].sort((a, b) => Date.parse(b.recorded_at) - Date.parse(a.recorded_at) || b.id - a.id).find(run => {
    const nightly = run.configuration['nightly'] as { series_key?: string } | undefined;
    const totals = run.metrics.request_totals;
    return (!sameEnvironment || nightly?.series_key === deployment.series_key) && canonical(run.configuration['serving']) === current
      && run.sample_size > 0 && totals?.successful === run.sample_size && totals.total === run.sample_size
      && totals.errored === 0 && totals.incomplete === 0;
  }) ?? null;
}

/** A manual run can show its change from the explicitly labeled first dataset baseline. */
export function deployedResult(run: ModelProviderBenchmark, runs: readonly ModelProviderBenchmark[]) {
  const row = { ...benchmarkResultRow(run, runs), startingBaseline: false };
  if (run.configuration['nightly'] || row.before !== null) return row;
  const reference = benchmarkProgress(runs).find(chart => chart.runIds.includes(run.id))?.reference;
  if (!reference) return row;
  const before = comparisonValue(reference, 'throughput');
  return { ...row, startingBaseline: true, before, baselineId: reference.id,
    delta: before !== null && before > 0 && row.after !== null ? (row.after / before - 1) * 100 : null,
    comparisonNote: `Historical comparison with the starting dataset baseline #${reference.id}` };
}

@Component({
  selector: 'app-deployed-configuration', standalone: true, imports: [DatePipe, DecimalPipe, RouterLink],
  templateUrl: './deployed-configuration.html', styleUrl: './deployed-configuration.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class DeployedConfiguration implements OnDestroy {
  readonly pairId = input.required<number>();
  readonly providerName = input.required<string>();
  readonly runs = input.required<readonly ModelProviderBenchmark[]>();
  private readonly http = inject(HttpClient);
  readonly state = signal<DeploymentStatus | null>(null);
  readonly error = signal(false);
  readonly refreshing = signal(false);
  readonly answerLengthDetails = signal<ReadonlyMap<number, AnswerLengthDetails>>(new Map());
  readonly datasetLabel = benchmarkDatasetLabel;
  readonly deployment = computed(() => this.state()?.deployment);
  readonly workerStatus = computed(() => {
    const deployment = this.deployment();
    if (this.error()) return 'Status check failed';
    if (!this.state()) return 'Checking…';
    if (deployment?.available) {
      if (deployment.maintenance) return 'Benchmark maintenance';
      return (deployment.active_replicas ?? 0) > 1 ? `Serving · ${deployment.active_replicas} replicas` : 'Serving';
    }
    const labels: Record<string, string> = {
      offline: 'Worker offline', waiting: 'Waiting for telemetry', sleeping: 'Model sleeping', cold: 'Model cold',
      starting: 'Model starting', configured: 'Configured · no active replica', stopped: 'Model stopped',
      no_lane: 'No model lane reported', error: 'Worker reported a model error', not_ready: 'Model not ready',
      stale: 'Worker report expired', unreachable: 'Worker unreachable', transitioning: 'Deployment in progress',
    };
    return labels[deployment?.status ?? ''] ?? 'No live status';
  });
  readonly measurement = computed(() => {
    const deployment = this.deployment();
    return deployment ? deployedMeasurement(deployment, this.runs().filter(run => run.model_provider_id === this.pairId())) : null;
  });
  readonly deployedRun = computed(() => {
    const adopted = this.adoptionRun();
    if (!adopted) return this.measurement();
    // The ring identifies the applied settings. Live throughput still requires the same measurement series.
    return deployedMeasurement(this.deployment(), [adopted], false) ?? this.measurement();
  });
  readonly historicalMeasurement = computed(() => this.measurement() ?? deployedMeasurement(this.deployment(),
    this.runs().filter(run => run.model_provider_id === this.pairId()), false));
  readonly result = computed(() => this.historicalMeasurement() ? deployedResult(this.historicalMeasurement()!, this.runs()) : null);
  readonly trialChanges = computed(() => this.state()?.active_trial?.changes.map(displayParameterChange) ?? []);
  readonly settingsGroups = computed(() => {
    const current = this.deployment();
    if (!current) return [];
    if (current.mixed_configuration) {
      return (current.replicas ?? []).map(lane => reportedSettings(lane.configuration, lane.lane_id));
    }
    if (current.available) return [reportedSettings(current.configuration)];
    if (current.configured_settings && Object.keys(current.configured_settings).length) {
      const settings = reportedSettings(current.configured_settings);
      if (current.status === 'configured') {
        const overrides = [...settings.primary.filter(item => item.captured), ...settings.additional];
        return overrides.length ? [{ ...settings, primary: overrides, additional: [] }] : [];
      }
      return [settings];
    }
    return [];
  });
  readonly hasUnverifiedSettings = computed(() => this.settingsGroups().some(group => group.primary.some(item => !item.captured || item.value === 'Custom')));
  readonly settingsHeading = computed(() => {
    const current = this.deployment();
    if (current?.available) return current.maintenance ? 'Settings during maintenance' : 'Active serving settings';
    return 'Worker-configured settings';
  });
  readonly statusMessage = computed(() => {
    const current = this.deployment();
    if (!current) return 'No worker report is available for this model.';
    if (current.available) return current.maintenance ? 'The worker is in benchmark maintenance. Production settings await confirmation.' : '';
    switch (current.status) {
      case 'offline': return 'The worker is offline. Its current serving settings are unknown.';
      case 'stale': return 'The last runtime report has expired. Refresh to request a new report.';
      case 'waiting': return 'Waiting for a timestamped runtime report from the worker.';
      case 'unreachable': return 'The worker did not answer the status request.';
      case 'transitioning': return 'The worker is updating its model lanes. Current settings are awaiting confirmation.';
      case 'configured': return 'Serving settings will be available when a lane starts running this model.';
      case 'no_lane': return 'The worker has no lane for this model.';
      default: return 'No replica is currently confirmed to be serving this model.';
    }
  });
  readonly selection = computed(() => this.state()?.selection);
  readonly selectionMetric = selectionMetric;
  readonly comparisonsWithNotes = computed(() => this.selection()?.comparisons.filter(comparison => comparison.issues.length || comparison.length_mismatches) ?? []);
  readonly adoption = computed(() => this.state()?.optimizer?.production_adoption);
  readonly adoptionRun = computed(() => {
    const benchmarkId = this.adoption()?.benchmark_id;
    return this.runs().find(run => run.id === benchmarkId && run.model_provider_id === this.pairId());
  });
  readonly recordedConfiguration = recordConfiguration;
  private timer?: ReturnType<typeof setTimeout>;
  private generation = 0;
  private destroyed = false;

  constructor() {
    effect(() => {
      const id = this.pairId();
      this.state.set(null);
      this.error.set(false);
      this.answerLengthDetails.set(new Map());
      void this.load(id, ++this.generation);
    });
  }

  async loadAnswerLengthDetails(benchmarkId: number): Promise<void> {
    const current = this.answerLengthDetails().get(benchmarkId);
    if (current !== undefined && current !== 'error') return;
    const pairId = this.pairId();
    const generation = this.generation;
    this.setAnswerLengthDetails(benchmarkId, 'loading');
    let details: AnswerLengthDetails;
    try {
      const status = await firstValueFrom(this.http.post<DeploymentStatus>(
        '/api/logosdb/model_benchmarks/nightly/status', { model_provider_id: pairId, length_comparison_id: benchmarkId }));
      details = status.selection?.comparisons.find(item => item.benchmark_id === benchmarkId)?.length_changes ?? [];
    } catch {
      details = 'error';
    }
    if (!this.destroyed && generation === this.generation && pairId === this.pairId()) {
      this.setAnswerLengthDetails(benchmarkId, details);
    }
  }

  lengthChangeNearBoundary(percent: number): boolean {
    // Two decimal places can otherwise make a flagged value look exactly at the limit.
    return Math.abs(percent) < 20.005;
  }

  private setAnswerLengthDetails(benchmarkId: number, details: AnswerLengthDetails): void {
    this.answerLengthDetails.update(current => new Map(current).set(benchmarkId, details));
  }
  ngOnDestroy(): void { this.destroyed = true; this.generation++; clearTimeout(this.timer); }
  refresh(): void {
    if (!this.refreshing()) void this.load(this.pairId(), this.generation, true);
  }
  private async load(id: number, generation: number, requestWorkerReport = false): Promise<void> {
    this.refreshing.set(true);
    clearTimeout(this.timer);
    try {
      const state = await firstValueFrom(this.http.post<DeploymentStatus>(
        '/api/logosdb/model_benchmarks/nightly/status', { model_provider_id: id, ...(requestWorkerReport ? { refresh_deployment: true } : {}) }));
      if (this.destroyed || generation !== this.generation) return;
      this.state.set(state); this.error.set(false);
    } catch {
      if (this.destroyed || generation !== this.generation) return;
      this.state.set(null); this.error.set(true);
    } finally {
      if (!this.destroyed && generation === this.generation) {
        this.refreshing.set(false);
        this.timer = setTimeout(() => void this.load(id, generation), 15000);
      }
    }
  }
}
