import { afterNextRender, inject, Injector, LOCALE_ID, ChangeDetectionStrategy, Component, computed, ElementRef, input, output, signal, viewChild } from '@angular/core';
import { DatePipe, DecimalPipe, formatNumber } from '@angular/common';
import { TumAetUiAccordionComponent, TumAetUiAccordionPanelComponent } from '@tumaet/ui-angular';
import { RouterLink } from '@angular/router';
import { benchmarkDurationPair, formatBenchmarkDuration, formatBenchmarkIssue } from '../../shared/utils/benchmark-duration';
import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { ModalFormComponent } from '../../shared/components/modal/modal-form/modal-form';
import { benchmarkConfigurationItems, benchmarkDatasetLabel, servingConfigurationItems } from './benchmark-configuration';
import { comparisonValue } from './benchmark-comparison';
import { BenchmarkChangeButton } from './benchmark-change-button';
import { benchmarkProgress, recordConfiguration } from './benchmark-progress';
import { batchingSignature } from './benchmark-isolation';
import { benchmarkResultRow, SavedNightlyComparison } from './benchmark-result-row';

type ResultColumn = 'runId' | 'measuredFrom' | 'before' | 'after' | 'delta';

@Component({
  selector: 'app-benchmark-results',
  standalone: true,
  imports: [TumAetUiAccordionComponent, TumAetUiAccordionPanelComponent, DatePipe, DecimalPipe, ModalFormComponent, RouterLink, BenchmarkChangeButton],
  templateUrl: './benchmark-results.html',
  styleUrl: './benchmark-results.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class BenchmarkResults {
  readonly configuration = recordConfiguration;
  readonly datasetLabel = benchmarkDatasetLabel;
  readonly runs = input.required<readonly ModelProviderBenchmark[]>();
  readonly workerName = input<string | null>(null);
  readonly deployedBenchmarkIds = input<ReadonlySet<number>>(new Set<number>());
  readonly lastAdoptionId = input<number | null>(null);
  private readonly injector = inject(Injector);
  private readonly locale = inject(LOCALE_ID);
  readonly selectedRunId = input<number | null>(null);
  readonly loading = input(false);
  readonly loadError = input(false);
  readonly closeSelectedRun = output<void>();
  readonly showProgress = input(true);
  readonly showHistory = input(true);
  readonly selectedRow = computed(() => {
    const row = this.rows().find(item => item.run.id === this.selectedRunId());
    if (!row) return null;
    const confirmation = row.isNightlyTrial && !row.isConfirmation && row.baselineId
      ? this.runs().find(candidate => {
        const replay = candidate.configuration['nightly'] as SavedNightlyComparison | undefined;
        return candidate.model_provider_id === row.run.model_provider_id && replay?.confirms_benchmark_id === row.run.id
          && replay.baseline_id === row.baselineId;
      }) : undefined;
    const formatRate = (rate: number | null) => rate === null ? '—' : formatNumber(rate, this.locale, '1.1-1');
    const metrics = row.metrics.map(metric => {
      const [before, after] = metric.duration ? benchmarkDurationPair(metric.before, metric.after)
        : [formatRate(metric.before), formatRate(metric.after)];
      return { label: metric.label, before, after, change: metric.change };
    });
    const variants = row.isBaseline ? this.rows().filter(trial => trial.baselineId === row.runId
      && trial.isNightlyTrial && !trial.isConfirmation && !trial.confirmsId
      && trial.run.model_provider_id === row.run.model_provider_id).sort((a, b) => a.runId - b.runId) : [];
    const repeat = row.recheck;
    const repeatMedian = benchmarkDurationPair(repeat?.repeat_baseline?.median_latency_ms, repeat?.repeat_candidate?.median_latency_ms);
    const repeatP95 = benchmarkDurationPair(repeat?.repeat_baseline?.p95_latency_ms, repeat?.repeat_candidate?.p95_latency_ms);
    return { ...row, metrics, variants, confirmationId: confirmation?.id, repeatMedian, repeatP95,
      medianSpread: formatBenchmarkDuration(repeat?.baseline_median_spread_ms),
      p95Spread: formatBenchmarkDuration(repeat?.baseline_p95_spread_ms),
      repeatIssues: repeat?.repeat_issues?.map(formatBenchmarkIssue),
    };
  });
  private readonly timelineScroll = viewChild<ElementRef<HTMLElement>>('timelineScroll');
  readonly progress = computed(() => benchmarkProgress(this.runs(), this.locale));
  readonly progressKey = signal('');
  readonly deploymentGroups = computed(() => {
    const ids = this.deployedBenchmarkIds();
    return new Map(this.progress().flatMap(group => {
      const deployed = group.points.filter(point => ids.has(point.run.id)).at(-1);
      return deployed ? [[group.key, deployed] as const] : [];
    }));
  });
  readonly activeProgress = computed(() => {
    const charts = this.progress();
    return charts.find(group => group.key === this.progressKey())
      ?? charts.find(group => this.deploymentGroups().has(group.key))
      ?? charts.find(group => group.runIds.includes(this.lastAdoptionId() ?? -1))
      ?? charts[0];
  });
  readonly deployedPoint = computed(() => {
    const chart = this.activeProgress();
    return chart ? this.deploymentGroups().get(chart.key) : undefined;
  });
  readonly lastAdoptionPoint = computed(() => {
    const id = this.lastAdoptionId();
    return this.activeProgress()?.points.find(point => point.run.id === id);
  });
  readonly timelineLimit = 6;
  readonly expandedTimeline = signal<string | null>(null);
  readonly timelineRuns = computed(() => {
    const chart = this.activeProgress();
    if (!chart) return [];
    if (this.expandedTimeline() === chart.key) return chart.points;
    return chart.points.slice(-this.timelineLimit);
  });
  readonly visibleSettingsChanges = computed(() => this.timelineRuns().some(point => point.settingsChange));
  readonly showAll = signal(false);
  readonly sort = signal<{ key: ResultColumn; direction: 'ascending' | 'descending' } | null>(null);
  readonly columns: readonly { key: ResultColumn; label: string }[] = [
    { key: 'runId', label: 'Run' }, { key: 'measuredFrom', label: 'Measured from → to' },
    { key: 'before', label: 'Before' }, { key: 'after', label: 'After' }, { key: 'delta', label: 'Change' },
  ];
  readonly sortedRows = computed(() => {
    const sort = this.sort();
    if (!sort) return this.rows();
    return [...this.rows()].sort((a, b) => {
      const left = a[sort.key], right = b[sort.key];
      if (left === null) return right === null ? 0 : 1;
      if (right === null) return -1;
      return sort.direction === 'ascending' ? left - right : right - left;
    });
  });
  readonly datasetGroups = computed(() => {
    const groups = new Map<string, { key: string; label: string; rows: ReturnType<BenchmarkResults['rows']> }>();
    // Dataset order stays newest first; sorting changes the runs within each dataset.
    for (const row of this.rows()) {
      const workload = row.run.configuration['workload'] as { id?: string } | undefined;
      const key = workload?.id ? `requests:${workload.id}` : row.run.dataset;
      if (!groups.has(key)) groups.set(key, { key, label: benchmarkDatasetLabel(row.run), rows: [] });
    }
    for (const row of this.sortedRows()) {
      const workload = row.run.configuration['workload'] as { id?: string } | undefined;
      groups.get(workload?.id ? `requests:${workload.id}` : row.run.dataset)!.rows.push(row);
    }
    return [...groups.values()].map(group => ({ ...group,
      visible: this.showAll() ? group.rows : group.rows.slice(0, 5) }));
  });
  readonly visibleRows = computed(() => this.datasetGroups().flatMap(group => group.visible));
  readonly hasMore = computed(() => this.datasetGroups().some(group => group.rows.length > 5));

  sortBy(key: ResultColumn): void {
    this.sort.update(previous => previous?.key === key
      ? previous.direction === 'ascending' ? { key, direction: 'descending' } : null
      : { key, direction: 'ascending' });
  }

  toggleTimeline(key: string): void {
    if (this.expandedTimeline() === key) {
      this.expandedTimeline.set(null);
      return;
    }
    this.expandedTimeline.set(key);
    afterNextRender(() => {
      const timeline = this.timelineScroll()?.nativeElement;
      if (timeline && this.expandedTimeline() === key && this.activeProgress()?.key === key) {
        timeline.scrollLeft = timeline.scrollWidth - timeline.clientWidth;
      }
    }, { injector: this.injector });
  }

  focusTimelineBenchmark(id: number): void {
    const focusRun = () => {
      const link = this.timelineScroll()?.nativeElement.querySelector<HTMLAnchorElement>(`.timeline-run[data-benchmark-id="${id}"]`);
      link?.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
      link?.focus({ preventScroll: true });
    };
    if (this.timelineRuns().some(point => point.run.id === id)) {
      focusRun();
    } else if (this.activeProgress()?.runIds.includes(id)) {
      this.expandedTimeline.set(this.activeProgress()!.key);
      afterNextRender(focusRun, { injector: this.injector });
    }
  }

  readonly topRuns = computed(() => {
    const best = new Map<number, ModelProviderBenchmark>();
    const workloads = new Map<number, string>();
    for (const run of [...this.runs()].sort((a, b) => Date.parse(b.recorded_at) - Date.parse(a.recorded_at) || b.id - a.id)) {
      const totals = run.metrics.request_totals;
      const rate = comparisonValue(run, 'throughput');
      if (rate === null || run.sample_size <= 0 || totals?.successful !== run.sample_size
        || totals.total !== run.sample_size || totals.errored !== 0 || totals.incomplete !== 0) continue;
      const workload = batchingSignature(run) ?? `uncaptured:${run.id}`;
      if (!workloads.has(run.model_provider_id)) workloads.set(run.model_provider_id, workload);
      if (workloads.get(run.model_provider_id) !== workload) continue;
      const previous = best.get(run.model_provider_id);
      if (!previous || rate > comparisonValue(previous, 'throughput')!
        || (rate === comparisonValue(previous, 'throughput') && run.id > previous.id)) {
        best.set(run.model_provider_id, run);
      }
    }
    return [...best.values()].sort((a, b) => a.provider_name.localeCompare(b.provider_name) || a.model_provider_id - b.model_provider_id).map(run => ({
      run, rate: comparisonValue(run, 'throughput'),
      workload: benchmarkConfigurationItems(run), parameters: servingConfigurationItems(run),
    }));
  });
  readonly rows = computed(() => [...this.runs()].sort((a, b) => Date.parse(b.recorded_at) - Date.parse(a.recorded_at) || b.id - a.id)
    .map(run => benchmarkResultRow(run, this.runs())));
}
