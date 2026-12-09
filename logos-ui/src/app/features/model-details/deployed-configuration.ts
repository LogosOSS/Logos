import { ChangeDetectionStrategy, Component, computed, effect, inject, input, OnDestroy, signal } from '@angular/core';
import { DatePipe, DecimalPipe } from '@angular/common';
import { TumAetUiAccordionComponent, TumAetUiAccordionPanelComponent } from '@tumaet/ui-angular';
import { RouterLink } from '@angular/router';
import { HttpClient } from '@angular/common/http';
import { firstValueFrom } from 'rxjs';
import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { BenchmarkSelectionMetrics, NodeDeploymentReplica, RESPONSE_TIME_POLICY, selectionMetric } from '../../shared/models/node-config.model';
import { formatBenchmarkDuration, formatBenchmarkIssue } from '../../shared/utils/benchmark-duration';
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
  replicas?: NodeDeploymentReplica[];
  resolved_kv_cache_dtype?: string;
  observed_at?: string | null;
  lane_state?: string;
  maintenance: boolean;
  series_key?: string | null;
  configuration: Record<string, unknown>;
}

const NIGHTLY_SETTINGS = ['max_num_seqs', 'max_num_batched_tokens', 'kv_cache_dtype', 'enable_prefix_caching', 'speculative_config'];

function reportedSettings(configuration: Record<string, unknown>, laneId?: string | null, resolvedPrecision?: string) {
  const parameters = servingConfigurationItems({ configuration: { serving: configuration } });
  const primary = NIGHTLY_SETTINGS.map(key => parameters.find(item => item.key === key)!)
    .map(item => item.key === 'max_num_seqs' && item.value === '0' ? { ...item, value: 'Auto' } : item);
  const additional = parameters.filter(item => item.captured && !NIGHTLY_SETTINGS.includes(item.key));
  const dtype = primary.findIndex(item => item.key === 'kv_cache_dtype' && item.captured);
  if (dtype >= 0) {
    const mode = primary[dtype].value === 'auto' ? 'Auto' : primary[dtype].value;
    primary[dtype] = { ...primary[dtype], value: resolvedPrecision && resolvedPrecision !== mode ? `${mode} (${resolvedPrecision})` : mode };
  }
  const rawSpeculation = configuration['speculative_config'];
  if (typeof rawSpeculation === 'string' && rawSpeculation.startsWith('{')
    && primary.some(item => item.value === 'N-gram · 3 draft tokens')) {
    const config = JSON.parse(rawSpeculation);
    additional.push({ key: 'prompt_lookup', label: 'N-gram lookup range', value: `${config.prompt_lookup_min}–${config.prompt_lookup_max} tokens`, captured: true });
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
  const reference = benchmarkProgress(runs).flatMap(chart => chart.points).find(point => point.run.id === run.id)?.matchingBaseline;
  if (!reference) return row;
  const before = comparisonValue(reference, 'throughput');
  return { ...row, startingBaseline: true, before, baselineId: reference.id,
    delta: before !== null && before > 0 && row.after !== null ? (row.after / before - 1) * 100 : null,
    comparisonNote: `Historical comparison with the starting dataset baseline #${reference.id}` };
}

@Component({
  selector: 'app-deployed-configuration', standalone: true, imports: [TumAetUiAccordionComponent, TumAetUiAccordionPanelComponent, DatePipe, DecimalPipe, RouterLink],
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
  readonly visible = input(true);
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
    return deployedMeasurement(this.deployment(), [adopted]) ?? this.measurement();
  });
  readonly historicalMeasurement = computed(() => this.measurement() ?? deployedMeasurement(this.deployment(),
    this.runs().filter(run => run.model_provider_id === this.pairId()), false));
  readonly result = computed(() => this.historicalMeasurement() ? deployedResult(this.historicalMeasurement()!, this.runs()) : null);
  readonly trialChanges = computed(() => this.state()?.active_trial?.changes.map(displayParameterChange) ?? []);
  readonly settingsGroups = computed(() => {
    const current = this.deployment();
    if (!current) return [];
    if (current.mixed_configuration) {
      return (current.replicas ?? []).map(lane => reportedSettings(lane.configuration, lane.lane_id, lane.resolved_kv_cache_dtype));
    }
    if (current.available) return [reportedSettings(current.configuration, undefined, current.resolved_kv_cache_dtype)];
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
  readonly missingSettings = computed(() => this.settingsGroups().flatMap(group =>
    group.primary.filter(item => !item.captured || item.value === 'Custom').map(item => item.label)));
  readonly incompleteRun = computed(() => {
    const current = this.deployment();
    if (!current?.available || current.maintenance || current.mixed_configuration || this.historicalMeasurement()) return null;
    let best: { id: number; fields: string[]; matches: number } | null = null;
    for (const run of this.runs()) {
      if (run.model_provider_id !== this.pairId()) continue;
      const serving = run.configuration['serving'] as Record<string, unknown> | undefined;
      if (!serving) continue;
      const parameters = servingConfigurationItems(run);
      const missing = parameters.filter(item => NIGHTLY_SETTINGS.includes(item.key) && (!item.captured || item.value === 'Custom'));
      if (!missing.length) continue;
      const known = parameters.filter(item => item.captured && item.value !== 'Custom');
      if (!known.length) continue;
      const conflicts = Object.entries(serving).some(([key, value]) => key !== 'command' && value != null
        && !missing.some(item => item.key === key) && canonical(current.configuration[key]) !== canonical(value));
      if (!conflicts && (!best || known.length > best.matches || (known.length === best.matches && run.id > best.id))) {
        best = { id: run.id, fields: missing.map(item => item.label), matches: known.length };
      }
    }
    return best;
  });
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
      case 'stale': return 'The last worker report has expired. Checking for a current report.';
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
  readonly bestResults = computed(() => {
    const selection = this.selection();
    return [
      { label: 'Best measured result', icon: 'pi-trophy', result: selection?.best_observed },
      { label: 'Best passing result', icon: 'pi-check-circle', result: selection?.best_eligible },
    ].flatMap(({ label, icon, result }) => {
      if (!result) return [];
      const latency = { label: 'Median response time', value: formatBenchmarkDuration(result.median_latency_ms) };
      const rate = { label: 'Output', value: result.throughput == null ? '—' : `${result.throughput.toFixed(1)} tok/s` };
      const metrics = result.selection_policy === RESPONSE_TIME_POLICY ? [latency, rate] : [rate, latency];
      return [{ label, icon, id: result.benchmark_id, excluded: result.issues.length > 0, metrics }];
    });
  });

  readonly formatSelectionIssue = formatBenchmarkIssue;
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
    effect(onCleanup => {
      const id = this.pairId();
      const visible = this.visible();
      this.state.set(null);
      this.error.set(false);
      this.answerLengthDetails.set(new Map());
      const generation = ++this.generation;
      if (!visible) return;
      let loading = false;
      const poll = async () => {
        if (document.hidden || loading || generation !== this.generation) return;
        loading = true;
        clearTimeout(this.timer);
        try {
          let state = await this.readStatus(id);
          if (generation !== this.generation) return;
          this.state.set(state);
          if (['stale', 'waiting'].includes(state.deployment?.status ?? '') && !document.hidden) {
            state = await this.readStatus(id, true);
            if (generation !== this.generation) return;
            this.state.set(state);
          }
          this.error.set(false);
        } catch {
          if (generation === this.generation) { this.state.set(null); this.error.set(true); }
        } finally {
          loading = false;
          if (generation === this.generation) this.timer = setTimeout(poll, 15000);
        }
      };
      void poll();
      document.addEventListener('visibilitychange', poll);
      onCleanup(() => {
        this.generation++;
        clearTimeout(this.timer);
        document.removeEventListener('visibilitychange', poll);
      });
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
  private readStatus(id: number, probe = false): Promise<DeploymentStatus> {
    return firstValueFrom(this.http.post<DeploymentStatus>('/api/logosdb/model_benchmarks/nightly/status', {
      model_provider_id: id, ...(probe ? { refresh_deployment: true } : {}),
    }));
  }
}
