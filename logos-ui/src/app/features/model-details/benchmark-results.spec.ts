import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';
import { TestBed } from '@angular/core/testing';
import { NavigationEnd, Router, provideRouter } from '@angular/router';
import { RouterTestingHarness } from '@angular/router/testing';
import { filter, firstValueFrom } from 'rxjs';
import { ModelManagementService } from '../../core/services/model-management.service';
import { Model } from '../../shared/models/model.model';
import { ModelProviderBenchmark } from '../../shared/models/provider.model';
import { benchmarkProgress, recordConfiguration } from './benchmark-progress';
import { BenchmarkResults } from './benchmark-results';
import { ModelDetails } from './model-details';

beforeEach(() => TestBed.configureTestingModule({ providers: [provideRouter([])] }));

function run(id: number, rate: number, baseline?: number, pair = 1): ModelProviderBenchmark {
  return { id, model_provider_id: pair, model_id: 1, model_name: 'Model', provider_id: pair,
    provider_name: 'Worker', dataset: 'openai/gsm8k', sample_size: 50, recorded_at: '2026-10-21T04:00:00Z',
    configuration: baseline ? { nightly: { baseline_id: baseline, parameters: { max_num_seqs: 8 }, original: { max_num_seqs: 4 } } } : {},
    metrics: { request_totals: { successful: 50, total: 50, errored: 0, incomplete: 0 },
      output_tokens_per_second: { successful: { mean: rate, percentiles: { p50: rate, p95: rate, p99: rate } } } } };
}

describe('Benchmark result baseline', () => {
  it('distinguishes a successful diagnostic repeat from production adoption and shows recorded coding checks', async () => {
    const baseline = run(1, 50, 1), trial = run(2, 55, 1);
    Object.assign(trial.configuration['nightly'] as object, {
      selection_policy: 'end_to_end_latency_v1', eligible_for_selection: false,
      selection_issues: ['p95 request latency increased from 64000 to 65000 ms'],
      p95_recheck: {
        status: 'completed', repeat_baseline: { median_latency_ms: 35500, p95_latency_ms: 65000 },
        repeat_candidate: { median_latency_ms: 34900, p95_latency_ms: 64990 },
        baseline_median_spread_ms: 200, baseline_p95_spread_ms: 1000, repeat_passed: true,
      },
    });
    trial.metrics.coding_quality = { passed_cases: 5, total_cases: 6, checked_requests: 2 };
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [baseline, trial]);
    fixture.componentRef.setInput('selectedRunId', 2);
    fixture.detectChanges();
    await fixture.whenStable();
    const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
    expect(dialog.textContent).toContain('5 of 6 test cases passed');
    expect(dialog.textContent).toContain('Difference between baseline runs · Median 200 ms · p95 1 s');
    expect(dialog.textContent).toContain('64.99 s');
    expect(dialog.textContent).toContain('The repeat passed');
    expect(dialog.textContent).toContain('Not eligible for automatic adoption');
  });

  it('groups by the frozen dataset identity across references and keeps names readable', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const first = run(1, 40), later = run(2, 50), other = run(3, 30);
    first.configuration = { workload: { id: 'a', name: 'Coding pilot' }, nightly: { reference_id: 1 } };
    later.configuration = { workload: { id: 'a', name: 'Coding pilot' }, nightly: { reference_id: 2 } };
    other.configuration = { workload: { id: 'b', name: 'Coding pilot' } };
    fixture.componentRef.setInput('runs', [first, later, other]);
    fixture.detectChanges();
    expect(fixture.componentInstance.datasetGroups().map(group => group.rows.map(row => row.run.id))).toEqual([[3], [2, 1]]);
    expect(fixture.nativeElement.querySelectorAll('.dataset-heading')).toHaveLength(2);
  });

  it.each(['runId', 'measuredFrom', 'before', 'after', 'delta'] as const)('restores the initial order after three clicks on %s', key => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(1, 40), run(2, 30), run(3, 50)]);
    const component = fixture.componentInstance;
    const initial = component.visibleRows().map(row => row.run.id);
    component.sortBy(key);
    expect(component.sort()?.direction).toBe('ascending');
    component.sortBy(key);
    expect(component.sort()?.direction).toBe('descending');
    component.sortBy(key);
    expect(component.sort()).toBeNull();
    expect(component.visibleRows().map(row => row.run.id)).toEqual(initial);
  });

  it('sorts by run and measured start time, with missing start times last', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const early = run(3, 40), late = run(1, 40), missing = run(2, 40);
    early.configuration = { measurement: { started_at: '2026-11-01T05:00:00Z' } };
    late.configuration = { measurement: { started_at: '2026-11-02T05:00:00Z' } };
    fixture.componentRef.setInput('runs', [early, late, missing]);
    const component = fixture.componentInstance;
    component.sortBy('runId');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([1, 2, 3]);
    component.sortBy('measuredFrom');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([3, 1, 2]);
    component.sortBy('measuredFrom');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([1, 3, 2]);
  });

  it('shows a baseline measurement once and links its tested variants with their parameter changes', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const baseline = run(10, 52, 10), trial = run(11, 51, 10), confirmation = run(12, 49, 10);
    baseline.configuration['nightly'] = { baseline_id: 10 };
    Object.assign(confirmation.configuration['nightly'] as object, { selection_source: 'confirmation', confirms_benchmark_id: 11 });
    fixture.componentRef.setInput('runs', [baseline, trial, confirmation, run(13, 55, 10, 2), run(14, 58, 14)]);
    fixture.componentRef.setInput('selectedRunId', 10);
    fixture.detectChanges();
    await fixture.whenStable();
    const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
    expect(Array.from(dialog.querySelectorAll('thead th'), th => th.textContent.trim())).toEqual(['Metric', 'Baseline']);
    expect(dialog.textContent).toContain('Baseline settings');
    expect(dialog.textContent).toContain('Sequences: 4 → 8');
    expect(Array.from(dialog.querySelectorAll('a'), a => a.getAttribute('href'))).toEqual(['/models/1/details?tab=performance&benchmark=11']);
  });

  it('shows the linked run in a dialog without expanding history or adding a table row', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const baseline = run(1, 40, 1), selected = run(2, 50, 1);
    Object.assign(selected.configuration['nightly'] as object, { selection_source: 'agent' });
    fixture.componentRef.setInput('runs', [baseline, selected, ...Array.from({ length: 8 }, (_, i) => run(i + 3, 20))]);
    fixture.componentRef.setInput('selectedRunId', 2);
    fixture.detectChanges();
    await fixture.whenStable();
    const result = document.querySelector('[role="dialog"]');
    expect(result?.textContent).toContain('Benchmark #2');
    expect(result?.textContent).toContain('Sequences: 4 → 8');
    expect(result?.textContent).toContain('Suggested by the Agent model');
    expect(result?.textContent).toContain('+25.0%');
    expect(fixture.nativeElement.querySelector('.run-history button').getAttribute('aria-expanded')).toBe('false');
    expect(fixture.nativeElement.querySelectorAll('tbody tr:not(.dataset-heading)')).toHaveLength(5);
  });

  it('shows paired response times, recorded selection and length warnings independently of throughput', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const baseline = run(1, 50, 1), trial = run(2, 40, 1);
    baseline.metrics.request_latency = { successful: { percentiles: { p50: 1.2, p95: 2, p99: 3 } } };
    trial.metrics.request_latency_ms = { successful: { percentiles: { p50: 960, p95: 2000, p99: 3000 } } };
    Object.assign(trial.configuration['nightly'] as object, {
      selection_policy: 'end_to_end_latency_v1', length_mismatches: 1, eligible_for_selection: true,
    });
    fixture.componentRef.setInput('runs', [baseline, trial]);
    fixture.componentRef.setInput('selectedRunId', 2);
    fixture.detectChanges();
    await fixture.whenStable();
    const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
    const metrics = Array.from(dialog.querySelectorAll('tbody tr'), row =>
      Array.from(row.querySelectorAll('th,td'), cell => cell.textContent.trim()));
    expect(metrics).toEqual([
      ['Median response time', '1.2 s', '960 ms', '-20.0%'],
      ['p95 response time', '2 s', '2 s', '0.0%'],
      ['Output (tok/s)', '50.0', '40.0', '-20.0%'],
    ]);
    expect(dialog.textContent).toContain('Passed the recorded adoption checks');
    expect(dialog.textContent).toContain('1 of 50 responses differed in length by more than 20%');
  });

  it('keeps a historical exclusion and shows missing response times as unavailable', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const baseline = run(1, 40, 1), trial = run(2, 50, 1);
    Object.assign(trial.configuration['nightly'] as object, {
      eligible_for_selection: false, selection_issues: ['1 answer length differs by more than 20% from baseline'],
    });
    fixture.componentRef.setInput('runs', [baseline, trial]);
    fixture.componentRef.setInput('selectedRunId', 2);
    fixture.detectChanges();
    await fixture.whenStable();
    const dialog = document.querySelector<HTMLElement>('[role="dialog"]')!;
    expect(dialog.textContent).toContain('Historical result');
    expect(dialog.textContent).toContain('Not eligible for automatic adoption: 1 answer length differs');
    expect(dialog.textContent).not.toContain('Answer length warning');
    expect(Array.from(dialog.querySelector('tbody tr')!.querySelectorAll('td'), cell => cell.textContent)).toEqual(['—', '—', '—']);
  });

  it('keeps a dialog open with an explanation if the selected benchmark disappears', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(1, 40)]);
    fixture.componentRef.setInput('selectedRunId', 1);
    fixture.detectChanges();
    await fixture.whenStable();

    fixture.componentRef.setInput('runs', []);
    fixture.detectChanges();
    expect(document.querySelector('[role="dialog"]')?.textContent).toContain('This benchmark is no longer available.');
  });
  it('starts collapsed and preserves the selected order when reopened', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(1, 50), run(2, 40)]);
    fixture.detectChanges();
    const history = fixture.nativeElement.querySelector('.run-history') as HTMLElement;
    const toggle = history.querySelector('button')!;
    expect(toggle.textContent).toContain('All benchmark runs');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(history.querySelector('.top-configurations h3')?.textContent).toBe('Highest recorded throughput');
    toggle.click();
    fixture.detectChanges();
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    (history.querySelectorAll('.sortable button')[3] as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(history.querySelectorAll('th')[4].getAttribute('aria-sort')).toBe('ascending');
    expect(fixture.componentInstance.visibleRows().map(row => row.run.id)).toEqual([2, 1]);
    toggle.click();
    fixture.detectChanges();
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    toggle.click();
    fixture.detectChanges();
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(fixture.componentInstance.visibleRows().map(row => row.run.id)).toEqual([2, 1]);
  });

  it('sorts all measurements before limiting the list, with invalid values last in both directions', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(1, 100), run(2, 0), run(3, 20), run(4, 20),
      run(5, 50), run(6, NaN), run(7, Infinity)]);
    const component = fixture.componentInstance;
    component.sortBy('after');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([2, 4, 3, 5, 1]);
    component.showAll.set(true);
    expect(component.visibleRows().map(row => row.run.id)).toEqual([2, 4, 3, 5, 1, 7, 6]);
    component.sortBy('after');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([1, 5, 4, 3, 2, 7, 6]);
  });

  it('sorts baseline values and percentage gains numerically, including losses and missing baselines', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(1, 40, 1), run(2, 20, 1), run(3, 40, 1),
      run(4, 80, 1), run(5, 100, 5), run(6, 110, 5), run(7, 50, 999)]);
    const component = fixture.componentInstance;
    component.showAll.set(true);
    component.sortBy('delta');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([2, 5, 3, 1, 6, 4, 7]);
    component.sortBy('delta');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([4, 6, 5, 3, 1, 2, 7]);
    component.sortBy('before');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([4, 3, 2, 1, 6, 5, 7]);
    component.sortBy('before');
    expect(component.visibleRows().map(row => row.run.id)).toEqual([6, 5, 4, 3, 2, 1, 7]);
  });

  it('keeps older runs available without expanding the initial result list', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', Array.from({ length: 7 }, (_, i) => run(i + 1, 40)));
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelectorAll('tbody tr:not(.dataset-heading)')).toHaveLength(5);
    fixture.nativeElement.querySelector('.results-more').click();
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelectorAll('tbody tr:not(.dataset-heading)')).toHaveLength(7);
  });

  it('compares only the explicitly linked baseline on the same deployment', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(1, 40, 1), run(2, 50, 1), run(3, 60), run(4, 80, 1, 2)]);
    const rows = fixture.componentInstance.rows();
    expect(rows.find(row => row.run.id === 2)?.delta).toBe(25);
    expect(rows.find(row => row.run.id === 1)?.before).toBe(40);
    expect(rows.find(row => row.run.id === 3)?.before).toBeNull();
    expect(rows.find(row => row.run.id === 4)?.before).toBeNull();
  });

  it('shows requested manual changes without inventing a throughput baseline', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const manual = run(5, 40);
    manual.configuration = { requested_overrides: { max_num_seqs: 8 } };
    fixture.componentRef.setInput('runs', [manual]);
    expect(fixture.componentInstance.rows()[0].changes).toEqual(['Sequences → 8']);
    expect(fixture.componentInstance.rows()[0].before).toBeNull();
  });

  it('leaves a deleted baseline and historical measurement times unknown', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', [run(2, 50, 1)]);
    expect(fixture.componentInstance.rows()[0].before).toBeNull();
    expect(fixture.componentInstance.rows()[0].measurement).toBeUndefined();
  });
});

function measured(id: number, rate: number, baseline: number, day: number, concurrency = 4): ModelProviderBenchmark {
  const result = run(id, rate, baseline);
  result.configuration = { ...result.configuration,
    serving: { tensor_parallel_size: 1, pipeline_parallel_size: 1, max_num_seqs: id === baseline ? 4 : 8 },
    measurement: { ended_at: `2026-10-${day}T05:10:00Z` },
    scenario: { spec: { data: [{ load_kwargs: { name: 'main', split: 'test' } }], seed: { value: 42 },
      data_column_mapper: { column_mappings: { text_column: 'question' } },
      backend: { extras: { body: { max_tokens: 512 } } } } },
    benchmark: { profile: { kind: 'concurrent' }, strategy: { max_concurrency: concurrency } },
  };
  return result;
}

describe('Benchmark detail navigation', () => {
  it('renders the model before the compact benchmark history arrives', async () => {
    TestBed.configureTestingModule({ providers: [
      provideRouter([{ path: 'models/:id/details', component: ModelDetails }]),
      provideHttpClient(),
      provideHttpClientTesting(),
    ] });
    const harness = await RouterTestingHarness.create('/models/1/details');
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/get_model').flush({ id: 1, name: 'Model' });
    await Promise.resolve();
    harness.detectChanges();

    const history = http.expectOne('/api/logosdb/model_benchmarks');
    expect(history.request.body).toEqual({ model_id: 1, summary_only: true });
    expect(harness.routeNativeElement?.querySelector('h1')?.textContent).toContain('Model');
    expect(harness.routeNativeElement?.querySelector('[aria-label="Loading performance"] .pi-spinner')).not.toBeNull();
    expect(harness.routeNativeElement?.textContent).not.toContain('No benchmark results available');

    history.flush({ benchmarks: [], pairs: [], runs: [] });
    http.expectOne('/api/logosdb/get_model_calibration_logs').flush({ logs: [] });
    http.expectOne('/api/logosdb/get_model_prices').flush({ providers: [] });
    await harness.fixture.whenStable();
    harness.detectChanges();
    expect(harness.routeNativeElement?.textContent).toContain('No benchmark results available');
  });

  it('opens direct links and preserves the worker, timeline, history and other URL parameters on close', async () => {
    const resultUrl = '/models/1/details?tab=performance&view=fixtures';
    TestBed.configureTestingModule({ providers: [
      provideRouter([{ path: 'models/:id/details', component: ModelDetails }]),
      provideHttpClient(),
      provideHttpClientTesting(),
      { provide: ModelManagementService, useValue: {
        getBenchmarkWorkerLimits: async () => ({ gpu_count: 1, current: {} }),
        getBenchmarkWorkloads: async () => [],
        getBenchmarkDatasetMetadata: async () => ({ dataset: 'openai/gsm8k', subset: 'main', split: 'test',
          splits: [{ subset: 'main', split: 'test' }], text_columns: ['question'] }),
      } },
    ] });
    const fetchModel = vi.spyOn(ModelDetails.prototype, 'fetchModel').mockImplementation(async function(this: ModelDetails) {
      this.model.set({ id: 1, name: 'Model' } as Model);
      this.performance.set([
        measured(1, 40, 1, 21), measured(2, 50, 1, 22),
        ...[measured(3, 80, 3, 21), measured(4, 90, 3, 22)]
          .map(row => ({ ...row, model_provider_id: 2, provider_id: 2, provider_name: 'Worker 2' })),
      ]);
      this.benchmarkPairs.set([1, 2].map(id => ({
        model_provider_id: id, provider_id: id, provider_name: `Worker ${id}`, provider_type: 'logosnode',
        model_id: 1, model_name: 'Model', endpoint_configured: true, authentication_configured: false,
      })));
      this.benchmarkAvailability.set(new Map([[1, 'online'], [2, 'online']]));
      this.loading.set(false);
    });
    const harness = await RouterTestingHarness.create(`${resultUrl}&benchmark=4#results`);
    fetchModel.mockRestore();
    const http = TestBed.inject(HttpTestingController);
    for (const request of http.match('/api/logosdb/model_benchmarks/nightly/status')) {
      request.flush({ enabled: false, status: 'disabled', recovery_required: false });
    }
    http.expectOne('/api/logosdb/request_latency_stats').flush({ range: { start: '', end: '' }, rows: [] });
    await harness.fixture.whenStable();
    const router = TestBed.inject(Router);
    async function navigateWith(action: () => void) {
      const navigation = firstValueFrom(router.events.pipe(filter(event => event instanceof NavigationEnd)));
      action();
      await navigation;
      harness.detectChanges();
      await harness.fixture.whenStable();
    }

    const view = harness.routeNativeElement!;
    const dialog = () => document.querySelector('[role="dialog"]');
    const selectedWorker = () => view.querySelector('.nightly-tile[aria-pressed="true"] .nightly-tile__name')?.textContent?.trim();
    const history = view.querySelector<HTMLElement>('.run-history')!;
    const toggle = history.querySelector('button')!;
    const timeline = view.querySelector<HTMLElement>('.timeline-scroll')!;
    expect(dialog()?.textContent).toContain('Benchmark #4');
    expect(selectedWorker()).toBe('Worker 2');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');

    const dialogClose = dialog()!.querySelector('button')!;
    await navigateWith(() => dialogClose.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })));
    expect(dialog()).toBeNull();
    expect(router.url).toBe(`${resultUrl}#results`);
    expect(selectedWorker()).toBe('Worker 2');

    toggle.click();
    harness.detectChanges();
    timeline.scrollLeft = 40;
    const historyLink = history.querySelector<HTMLAnchorElement>('a[href*="benchmark=2"]')!;
    historyLink.focus();
    await navigateWith(() => historyLink.click());
    expect(dialog()?.textContent).toContain('Benchmark #2');
    expect(router.url).toBe(`${resultUrl}&benchmark=2#results`);
    expect(selectedWorker()).toBe('Worker 2');
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(timeline.scrollLeft).toBe(40);

    const closeButton = Array.from(dialog()!.querySelectorAll('button')).find(button => button.textContent?.trim() === 'Close')!;
    await navigateWith(() => closeButton.click());
    expect(dialog()).toBeNull();
    expect(router.url).toBe(`${resultUrl}#results`);
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(document.activeElement).toBe(historyLink);
    http.verify();
  });
});

describe('Nightly progress', () => {
  it('describes the saved coding workload once and links the recorded replay to its own trial and worker', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const runs = [measured(1, 25, 1, 21), measured(2, 35, 1, 21), measured(3, 32, 1, 21)];
    for (const row of runs) {
      row.configuration['workload'] = { id: 'coding', request_count: 50, name: 'Qwen coding pilot · 50 realistic coding conversations · v3 · frozen 2026-11-12', created_at: '2026-11-12T04:00:00Z' };
    }
    const replay = runs[2];
    replay.configuration['nightly'] = { baseline_id: 1, selection_source: 'confirmation', confirms_benchmark_id: 2 };
    fixture.componentRef.setInput('runs', runs);
    fixture.componentRef.setInput('selectedRunId', 2);
    fixture.componentRef.setInput('lastAdoptionId', 3);
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('.benchmark-progress .results-note')?.textContent)
      .toContain('Qwen coding pilot v3 · 50 coding requests per run · 4 concurrent');
    const series = fixture.componentInstance.activeProgress()!;
    expect(series.label).toContain('Qwen coding pilot v3 · frozen 2026-11-12 · 50 coding requests per run');
    const withoutSuffix = { ...runs[0], configuration: { ...runs[0].configuration, workload: {
      id: 'coding', request_count: 50, name: 'Qwen coding pilot · 50 realistic coding conversations · v3', created_at: '2026-11-12T04:00:00Z',
    } } };
    expect(benchmarkProgress([withoutSuffix])[0].context).toBe(series.context);
    const qualityPilot = { ...runs[0], sample_size: 52,
      metrics: { ...runs[0].metrics, request_totals: { successful: 52, total: 52, errored: 0, incomplete: 0 } },
      configuration: { ...runs[0].configuration, workload: {
      id: 'checked-coding', request_count: 52, name: 'Qwen coding pilot · 50 conversations + 2 SQL checks · v4',
    } } };
    expect(benchmarkProgress([qualityPilot])[0].context).toBe('Qwen coding pilot v4 · 52 coding requests per run · 4 concurrent');
    const generic = { ...runs[0], configuration: { ...runs[0].configuration, workload: {
      id: 'demo', request_count: 50, name: 'Coding pilot', created_at: '2026-11-30T04:00:00Z',
    } } };
    expect(benchmarkProgress([generic])[0].context).toBe('Coding pilot · 50 requests per run · 4 concurrent');
    const dialog = () => document.querySelector('.benchmark-result-dialog')?.textContent;
    expect(dialog()).toContain('Confirmation run #3.');
    expect(dialog()).toContain('Automatic adoption confirmed.');
    fixture.componentRef.setInput('runs', [runs[0], runs[1], { ...replay, model_provider_id: 99 }]);
    fixture.detectChanges();
    expect(dialog()).toContain('No confirmation recorded.');
    expect(dialog()).not.toContain('Automatic adoption confirmed.');
  });

  it('keeps slower runs and compares each measurement with its own round baseline', () => {
    const rows = [measured(3, 42, 3, 22), measured(4, 44, 3, 22), measured(5, 39, 3, 22),
      measured(1, 40, 1, 21), measured(2, 38, 1, 21)];
    const chart = benchmarkProgress(rows)[0];
    expect(chart.reference.id).toBe(3);
    expect(chart.points.map(point => point.run.id)).toEqual([1, 2, 3, 4, 5]);
    expect(chart.points.map(point => point.gain)).toEqual([0, expect.closeTo(-5), 0,
      expect.closeTo(100 * (44 / 42 - 1)), expect.closeTo(100 * (39 / 42 - 1))]);
    expect(chart.points.filter(point => point.isBaseline).map(point => point.run.id)).toEqual([1, 3]);
    expect(chart.ticks).toEqual([0, 10, 20, 30, 40, 50]);
    expect(chart.axisMax).toBe(50);
    expect(benchmarkProgress([...rows].reverse())[0].runIds).toEqual(chart.runIds);
  });

  it('keeps actual dates and configurations across worker releases and daily baselines', () => {
    const first = measured(1, 40, 1, 21), record = measured(2, 45, 1, 22), current = measured(3, 42, 3, 23);
    first.configuration['nightly'] = { baseline_id: 1, series_key: 'old-release' };
    record.configuration['nightly'] = { baseline_id: 1, series_key: 'old-release' };
    current.configuration['nightly'] = { baseline_id: 3, reference_id: 3, series_key: 'new-release' };
    const chart = benchmarkProgress([current, record, first])[0];
    expect(chart.points.map(point => [point.run.id, point.rate])).toEqual([[1, 40], [2, 45], [3, 42]]);
    expect(chart.reference.id).toBe(3);
    expect(chart.points[1].time).toBe(Date.parse('2026-10-22T05:10:00Z'));
    expect(recordConfiguration(chart.points[1].run)).toContain('Sequences 8');
    expect(chart.last).toBe(Date.parse('2026-10-23T05:10:00Z'));
  });

  it('shows manual measurements without inventing a baseline comparison', () => {
    const first = measured(1, 40, 1, 21), manual = measured(2, 38, 1, 22);
    delete manual.configuration['nightly'];
    const points = benchmarkProgress([first, manual])[0].points;
    expect(points.map(point => point.run.id)).toEqual([1, 2]);
    expect(points[1].gain).toBeNull();
    expect(points[1].baselineId).toBeUndefined();
  });

  it('plots prefix caching and N-gram trials against the round baseline', () => {
    const baseline = measured(1, 40, 1, 21), prefix = measured(2, 38, 1, 22), ngram = measured(3, 44, 1, 23);
    const preset = '{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}';
    for (const [run, enabled, speculative] of [[baseline, true, ''], [prefix, false, ''], [ngram, true, preset]] as const) {
      run.configuration['serving'] = { ...(baseline.configuration['serving'] as object),
        enable_prefix_caching: enabled, speculative_config: speculative };
    }
    expect(benchmarkProgress([baseline, prefix, ngram])[0].points.map(point => point.gain))
      .toEqual([0, expect.closeTo(-5), expect.closeTo(10)]);
    expect(recordConfiguration(prefix)).toContain('prefix caching disabled');
    expect(recordConfiguration(ngram)).toContain('N-gram · 3 draft tokens');
  });

  it('keeps different loads in timeline order and rejects changes to input generation within a comparison', () => {
    const changed = measured(7, 99, 1, 22);
    (changed.configuration['scenario'] as { spec: { seed: { value: number } } }).spec.seed.value = 99;
    const missing = measured(8, 99, 999, 22);
    const failed = measured(9, 99, 1, 22);
    failed.metrics.request_totals.errored = 1;
    const groups = benchmarkProgress([measured(1, 40, 1, 21), measured(2, 44, 1, 21),
      measured(3, 40, 3, 22, 8), measured(4, 48, 3, 22, 8), changed, missing, failed, run(10, 99, 1)]);
    expect(groups).toHaveLength(1);
    expect(groups[0].runIds).toEqual([1, 2, 3, 4]);
    expect(groups[0].context).not.toContain('concurrent');
    expect(groups[0].changes.map(point => [point.run.id, point.settingsChange])).toEqual([[3, 'Concurrent requests: 4 → 8']]);
  });

  it('gives simultaneous measurements separate links and keeps the same scale when older runs open', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const runs = Array.from({ length: 8 }, (_, i) => measured(i + 1, i === 0 ? 100 : 50, 1, 21));
    fixture.componentRef.setInput('runs', runs);
    fixture.detectChanges();
    const timeline = fixture.nativeElement.querySelector('.benchmark-progress');
    const links = () => [...timeline.querySelectorAll('.timeline-run')] as HTMLAnchorElement[];
    expect(links()).toHaveLength(6);
    expect(links().map(link => link.querySelector('.timeline-id')?.textContent)).toEqual(['#3', '#4', '#5', '#6', '#7', '#8']);
    expect(links()[5].getAttribute('aria-label')).toContain('Trial #8');
    expect(links()[5].getAttribute('href')).toContain('benchmark=8');
    expect(links()[0].querySelector<HTMLElement>('.timeline-stem')?.style.height).toBe('50%');
    timeline.querySelector('.timeline-toggle').click();
    fixture.detectChanges();
    expect(links()).toHaveLength(8);
    expect(links()[0].getAttribute('aria-label')).toContain('Baseline #1');
    expect(links()[0].querySelector<HTMLElement>('.timeline-stem')?.style.height).toBe('100%');
    timeline.querySelector('.timeline-toggle').click();
    fixture.detectChanges();
    expect(links()).toHaveLength(6);
    fixture.componentRef.setInput('runs', [runs[1]]);
    fixture.detectChanges();
    expect(links()).toHaveLength(0);
    expect(timeline.textContent).toContain('complete baseline');
    const checks = timeline.querySelector('.timeline-policy') as HTMLElement;
    expect(checks.closest('details')).toBeNull();
    expect(checks.querySelector('h4')?.textContent).toBe('What does Logos check?');
    expect([...checks.querySelectorAll('.timeline-policy__checks strong')].map(label => label.textContent))
      .toEqual(['Matched baseline', 'Complete responses', 'Faster responses']);
    expect(checks.textContent).toContain('over 20% trigger a warning');
    expect(checks.textContent).toContain('passing coding tests stay green');
    expect(checks.textContent).toContain('p95 stays at or below baseline');
  });

  it('opens at the latest run once and can reveal an older deployment among 50 runs', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const runs = Array.from({ length: 50 }, (_, index) => measured(index + 1, 50 + index, 1, 21));
    fixture.componentRef.setInput('runs', runs);
    fixture.componentRef.setInput('deployedBenchmarkIds', new Set([8]));
    fixture.detectChanges();

    const timeline = fixture.nativeElement.querySelector('.benchmark-progress') as HTMLElement;
    const marked = () => timeline.querySelector<HTMLAnchorElement>('.timeline-run--deployed');
    const jump = timeline.querySelector<HTMLButtonElement>('.timeline-deployment')!;
    expect(timeline.querySelectorAll('.timeline-run')).toHaveLength(6);
    expect(marked()).toBeNull();
    expect(jump.textContent).toContain('Matches active settings · #8');
    const scroll = timeline.querySelector<HTMLElement>('.timeline-scroll')!;
    Object.defineProperties(scroll, { scrollWidth: { value: 2000 }, clientWidth: { value: 400 } });
    const toggle = timeline.querySelector<HTMLButtonElement>('.timeline-toggle')!;
    toggle.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(scroll.scrollLeft).toBe(1600);
    scroll.scrollLeft = 350;
    fixture.componentRef.setInput('runs', [...runs]);
    fixture.detectChanges();
    expect(scroll.scrollLeft).toBe(350);
    toggle.click();
    fixture.detectChanges();
    toggle.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(scroll.scrollLeft).toBe(1600);
    expect(timeline.querySelectorAll('.timeline-run')).toHaveLength(50);
    expect(timeline.querySelectorAll('.timeline-run--deployed')).toHaveLength(1);
    jump.click();
    expect(document.activeElement).toBe(marked());

    fixture.componentRef.setInput('deployedBenchmarkIds', new Set());
    fixture.detectChanges();
    expect(marked()).toBeNull();
    expect(timeline.querySelector('.timeline-deployment')).toBeNull();

    fixture.componentRef.setInput('lastAdoptionId', 8);
    timeline.querySelector<HTMLButtonElement>('.timeline-toggle')?.click();
    fixture.detectChanges();
    const adoption = timeline.querySelector<HTMLButtonElement>('.timeline-deployment--historical')!;
    expect(adoption.textContent).toContain('Last adoption · #8');
    expect(timeline.querySelectorAll('.timeline-run')).toHaveLength(6);
    expect(marked()).toBeNull();
    adoption.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(document.activeElement?.getAttribute('aria-label')).toContain('Last confirmed adoption');
  });

  it('defaults to a deployment group and follows a different worker or workload selection', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const first = measured(1, 40, 1, 21), deployed = measured(2, 50, 1, 21);
    const newer = { ...measured(3, 45, 3, 22, 8), model_provider_id: 2, provider_id: 2, provider_name: 'Second worker' };
    fixture.componentRef.setInput('runs', [first, deployed, newer]);
    fixture.componentRef.setInput('deployedBenchmarkIds', new Set([2]));
    fixture.detectChanges();

    const content = fixture.nativeElement as HTMLElement;
    const picker = content.querySelector<HTMLSelectElement>('.timeline-dataset')!;
    expect(picker.selectedOptions[0].textContent).toContain('Matches active settings ·');
    expect(content.querySelector('.timeline-run--deployed')?.textContent).toContain('#2');

    picker.value = picker.options[0].value;
    picker.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    expect(picker.selectedOptions[0].textContent).toContain('Second worker');
    expect(content.querySelector('.timeline-run--deployed')).toBeNull();

    fixture.componentRef.setInput('deployedBenchmarkIds', new Set([2, 3]));
    fixture.detectChanges();
    expect(content.querySelector('.timeline-run--deployed')?.textContent).toContain('#3');
  });
});


describe('Top measured configuration', () => {
  it('keeps independent provider records and rejects partial or invalid measurements', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const partial = run(4, 999);
    partial.metrics.request_totals.successful = 49;
    const failed = run(5, 1000);
    failed.metrics.request_totals.errored = 1;
    fixture.componentRef.setInput('runs', [run(1, 40), run(2, 50), run(3, 30, undefined, 2), partial, failed, run(6, NaN)]);
    expect(fixture.componentInstance.topRuns().map(top => top.run.id)).toEqual([2, 3]);
  });

  it('does not rank an older faster workload against the latest recorded workload', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const old = measured(1, 100, 1, 20);
    const recent = measured(2, 40, 2, 21);
    recent.dataset = 'new/dataset';
    recent.recorded_at = '2026-10-22T04:00:00Z';
    fixture.componentRef.setInput('runs', [old, recent]);
    expect(fixture.componentInstance.topRuns()[0].run.id).toBe(2);
  });

  it('shows the winning saved parameters and recalculates after removal', () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const winner = run(2, 50);
    winner.configuration = { serving: { max_num_seqs: 20, enable_prefix_caching: false } };
    fixture.componentRef.setInput('runs', [run(1, 40), winner]);
    expect(fixture.componentInstance.topRuns()[0].parameters.find(item => item.key === 'max_num_seqs')?.value).toBe('20');
    expect(fixture.componentInstance.topRuns()[0].parameters.find(item => item.key === 'enable_prefix_caching')?.value).toBe('Disabled');
    fixture.componentRef.setInput('runs', [run(1, 40)]);
    expect(fixture.componentInstance.topRuns()[0].run.id).toBe(1);
  });
});


describe.each(['logos-replay', 'guidellm'])('Fixed request reference (%s)', (tool) => {
  function replay(id: number, rate: number, baseline = id, eligible = true, workload = 'a') {
    const row = run(id, rate, baseline);
    row.sample_size = 10;
    row.dataset = 'requests/' + workload;
    row.configuration = { tool, workload: { id: workload, request_count: 10 },
      nightly: { baseline_id: baseline, reference_id: 1, series_key: 'series', eligible_for_selection: eligible },
      benchmark: { profile: { kind: 'concurrent' }, strategy: { max_concurrency: 4 } },
      serving: { max_num_seqs: id === 1 ? 16 : 32, dtype: 'float16' },
      measurement: { ended_at: `2026-10-${20 + id}T04:00:00Z` } };
    row.metrics.request_totals = { successful: 10, total: 10, errored: 0, incomplete: 0 };
    row.metrics.aggregate_output_tokens_per_second = rate;
    return row;
  }

  it('keeps all complete observations and marks rejected faster trials', () => {
    const groups = benchmarkProgress([replay(1, 40), replay(2, 60, 1), replay(3, 20, 3),
      replay(4, 50, 3), replay(5, 100, 3, false), replay(6, 200, 3, true, 'other')]);
    expect(groups).toHaveLength(1);
    expect(groups[0].reference.id).toBe(3);
    expect(groups[0].points.map(point => point.run.id)).toEqual([1, 2, 3, 4, 5]);
    expect(groups[0].points[3].gain).toBe(150);
    expect(groups[0].points[4].selectionNote).toContain('Not eligible');
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', groups[0].points.map(point => point.run));
    fixture.detectChanges();
    const fastest = fixture.nativeElement.querySelector('.timeline-run[href*="benchmark=5"]');
    expect(fastest.textContent).toContain('100.0');
    expect(fastest.getAttribute('aria-label')).toContain('Excluded from adoption');
  });

  it('marks the first run with the new context limit and keeps one timeline per frozen workload', async () => {
    const fixture = TestBed.createComponent(BenchmarkResults);
    const rows = Array.from({ length: 10 }, (_, index) => {
      const id = index + 1;
      const row = replay(id, id + 30, id < 3 ? 1 : 3);
      delete row.configuration['serving'];
      row.configuration[id < 3 ? 'vllm' : 'serving'] = { max_model_len: id < 3 ? 16368 : 15360 };
      return row;
    });
    const mismatched = replay(12, 99, 1);
    mismatched.configuration['measurement'] = { ended_at: '2026-11-01T04:00:00Z' };
    mismatched.configuration['serving'] = { max_model_len: 15360 };
    const otherDataset = replay(11, 40, 11, true, 'b');
    for (const row of [...rows, mismatched, otherDataset]) {
      (row.configuration['workload'] as { name?: string }).name = 'Coding pilot';
    }
    fixture.componentRef.setInput('runs', [mismatched, otherDataset, ...[...rows].reverse()]);
    fixture.componentRef.setInput('deployedBenchmarkIds', new Set([2, 8]));
    fixture.detectChanges();
    const content = fixture.nativeElement as HTMLElement;
    const chart = fixture.componentInstance.activeProgress()!;
    expect(content.querySelectorAll('.timeline-dataset option')).toHaveLength(2);
    expect(chart.runIds).toEqual(rows.map(row => row.id));
    expect(chart.changes.map(point => point.run.id)).toEqual([3]);
    expect(content.querySelector('.timeline-deployment')?.textContent).toContain('#8');
    const change = content.querySelector<HTMLButtonElement>('.timeline-change')!;
    expect(change.textContent).toContain(chart.changes[0].settingsChange);
    const popup = () => document.querySelector<HTMLElement>('[role="dialog"][aria-label="Measurement settings change"]');
    change.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(popup()?.textContent).toContain('#2');
    expect(popup()?.textContent).toContain('#3');
    expect(popup()?.textContent).toContain('16,368');
    expect(popup()?.textContent).toContain('15,360');
    expect(content.querySelector('.timeline-scroll')?.contains(popup())).toBe(false);
    popup()!.querySelector<HTMLButtonElement>('.timeline-change-jump')!.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(document.activeElement).toBe(content.querySelector('[data-benchmark-id="3"]'));
    const marker = content.querySelector<HTMLButtonElement>('.timeline-change-marker')!;
    marker.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(marker.getAttribute('aria-expanded')).toBe('true');
    expect(popup()?.textContent).toContain('15,360');
    document.activeElement?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await fixture.whenStable();
    expect(popup()).toBeNull();
    expect(document.activeElement).toBe(marker);
    expect(content.querySelector('.timeline-settings-boundary a')?.getAttribute('aria-label')).toContain('Context limit per request');
    expect(content.querySelector('[data-benchmark-id="4"]')?.getAttribute('aria-label')).toContain('vs. baseline #3');
  });

  it('compares both neighboring runs and separates newly recorded fields from simultaneous tuning', () => {
    const first = replay(1, 40), lastTrial = replay(2, 42, 1), next = replay(3, 41), laterTrial = replay(4, 43, 3);
    const ngram = '{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}';
    first.configuration['serving'] = { max_num_seqs: 4, max_num_batched_tokens: 2000, speculative_config: '' };
    lastTrial.configuration['serving'] = { max_num_seqs: 5, max_num_batched_tokens: 2400, speculative_config: '' };
    next.configuration['serving'] = { max_num_seqs: 10, max_num_batched_tokens: 2560, speculative_config: ngram, kv_cache_dtype: 'auto' };
    laterTrial.configuration['serving'] = { ...next.configuration['serving'] as object, max_num_seqs: 12, speculative_config: '' };
    const chart = benchmarkProgress([laterTrial, next, first, lastTrial])[0];
    expect(chart.points.map(point => point.previousRunId)).toEqual([null, null, 2, null]);
    expect(chart.changes).toHaveLength(1);
    expect(chart.changes[0].settingsChange).toBe('KV cache dtype: Not recorded → auto');
    expect(chart.changes[0].settingsChanges).toEqual([
      { label: 'KV cache dtype', before: 'Not recorded', after: 'auto', boundary: true },
      { label: 'Max sequences', before: '5', after: '10', boundary: false },
      { label: 'Max batched tokens', before: '2,400', after: '2,560', boundary: false },
      { label: 'Speculative decoding', before: 'Off', after: 'N-gram · 3 draft tokens', boundary: false },
    ]);
  });

  it('preserves a missing batch limit and localizes the recorded context limits', () => {
    const before = replay(1, 40), after = replay(2, 41);
    before.configuration['vllm'] = { max_model_len: 16368, max_num_batched_tokens: 1792 };
    delete before.configuration['serving'];
    after.configuration['serving'] = { max_model_len: 15360 };
    const point = benchmarkProgress([before, after], 'de-DE')[0].changes[0];
    expect(point.settingsChange).toBe('Context limit per request: 16.368 → 15.360 tokens');
    expect(point.settingsChanges).toMatchObject([
      { label: 'Context limit per request', before: '16.368 tokens', after: '15.360 tokens', boundary: true },
      { label: 'Max batched tokens', before: '1.792', after: 'Not recorded', boundary: false },
    ]);
  });

  it('describes an opaque signature change without disclosing arbitrary keys or values', () => {
    const before = replay(1, 40), after = replay(3, 42);
    before.configuration['serving'] = { extra_args: ['--private-flag', 'first private value'] };
    after.configuration['serving'] = { extra_args: ['--private-flag', 'second private value'] };
    const changes = benchmarkProgress([before, after])[0].changes[0];
    expect(changes.settingsChanges).toMatchObject([
      { label: 'Other serving settings', before: 'Recorded', after: 'Different recorded value', boundary: true },
    ]);
    expect(changes.settingsChanges).toHaveLength(1);
    expect(changes.settingsChange).not.toContain('private');
  });

  it('marks a change of measurement engine on the same saved dataset', () => {
    const first = replay(1, 40), other = replay(3, 42);
    other.configuration['tool'] = tool === 'guidellm' ? 'logos-replay' : 'guidellm';
    const charts = benchmarkProgress([first, other]);
    expect(charts).toHaveLength(1);
    expect(charts[0].changes[0].settingsChange).toMatch(/Measurement engine: .* → .*/);
    expect(charts[0].label).toContain('GuideLLM');
    expect(charts[0].label).toContain('Legacy replay');
  });

  it('shows gains against the newly measured baseline after a configuration change', () => {
    const rows = [replay(1, 40), replay(2, 42, 1), replay(3, 44), replay(4, 41, 3)];
    const chart = benchmarkProgress(rows)[0];
    expect(chart.reference.id).toBe(3);
    expect(chart.points.map(point => point.gain)).toEqual([0, expect.closeTo(5), 0, expect.closeTo(100 * (41 / 44 - 1))]);
    const fixture = TestBed.createComponent(BenchmarkResults);
    fixture.componentRef.setInput('runs', rows);
    fixture.detectChanges();
    const links = fixture.nativeElement.querySelectorAll('.timeline-run');
    expect(links[3].textContent).toContain('-6.8%');
    expect(links[3].getAttribute('aria-label')).toContain('vs. baseline #3');
    expect(links[2].textContent).toContain('Baseline');
    expect(links[1].getAttribute('aria-label')).toContain('vs. baseline #1');
    expect(links[0].textContent).toContain('Baseline');
  });

  it('shows a completed regression instead of hiding it from the timeline', () => {
    const baseline = replay(1, 40), worse = replay(2, 38, 1);
    const chart = benchmarkProgress([worse, baseline])[0];
    expect(chart.points.map(point => point.run.id)).toEqual([1, 2]);
    expect(chart.points[1].gain).toBeCloseTo(-5);
    expect(chart.points[0].time).toBe(Date.parse('2026-10-21T04:00:00Z'));
  });
});
