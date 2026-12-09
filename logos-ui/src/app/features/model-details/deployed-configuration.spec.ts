import { TestBed } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { provideHttpClientTesting, HttpTestingController } from '@angular/common/http/testing';
import { provideRouter } from '@angular/router';
import { DeployedConfiguration, deployedMeasurement, deployedResult, DeploymentSnapshot } from './deployed-configuration';
import { benchmarkResultRow, displayParameterChange } from './benchmark-result-row';
import { ModelProviderBenchmark } from '../../shared/models/provider.model';

const deployment: DeploymentSnapshot = { available: true, maintenance: false, series_key: 'series', configuration: { max_num_seqs: 4, max_num_batched_tokens: 2048, kv_cache_dtype: 'auto', enable_prefix_caching: false, speculative_config: '' } };
function run(id: number): ModelProviderBenchmark {
  return { id, model_provider_id: 1, model_id: 1, provider_id: 1, model_name: 'Model', provider_name: 'Worker',
    recorded_at: `2026-11-0${id}T00:00:00Z`, dataset: 'requests/a', sample_size: 1,
    configuration: { serving: { ...deployment.configuration, command: 'vllm serve' }, nightly: { series_key: 'series', baseline_id: 1 } },
    metrics: { request_totals: { successful: 1, total: 1, errored: 0, incomplete: 0 }, aggregate_output_tokens_per_second: 29 } };
}

describe('Deployment status on Overview', () => {
  it('shows both batching limits when telemetry omits one and keeps the benchmark match unverified', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', [run(1)]);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({
      deployment: { ...deployment, configuration: { max_num_seqs: 4 } },
      optimizer: { production_adoption: { benchmark_id: 1, baseline_id: 1, baseline_throughput: 28, throughput: 29 } },
    });
    await Promise.resolve();
    fixture.detectChanges();
    const content: HTMLElement = fixture.nativeElement;
    const limits = () => Array.from(content.querySelectorAll('.key-parameters > div'), row =>
      [row.querySelector('dt')?.textContent, row.querySelector('dd')?.textContent].join(' '));

    expect(limits()).toEqual(['Max sequences 4', 'Max batched tokens Not reported', 'KV cache dtype Not reported',
      'Prefix caching Not reported', 'Speculative decoding Not reported']);
    expect(fixture.componentInstance.measurement()).toBeNull();
    expect(fixture.componentInstance.deployedRun()).toBeNull();
    const lastAdoption = content.querySelector('section[aria-label="Last confirmed adoption"]')!;
    expect(lastAdoption.textContent).toContain('Last confirmed adoption');
    expect(lastAdoption.textContent).toMatch(/28\.0\s*→.*29\.0 tok\/s/);
    expect(lastAdoption.textContent).toContain('Sequences 4 · batch tokens 2048');
    expect(lastAdoption.querySelector('a')?.getAttribute('href')).toContain('benchmark=1');

    fixture.componentInstance.state.update(state => ({
      ...state!, deployment: { ...deployment, configuration: { max_num_seqs: 0, max_num_batched_tokens: 2048 } },
    }));
    fixture.detectChanges();
    expect(limits().slice(0, 2)).toEqual(['Max sequences Auto', 'Max batched tokens 2048']);
    expect(fixture.componentInstance.measurement()).toBeNull();

    fixture.componentInstance.state.update(state => ({ ...state!, deployment }));
    fixture.detectChanges();
    expect(limits()).toEqual(['Max sequences 4', 'Max batched tokens 2048', 'KV cache dtype Auto', 'Prefix caching Disabled', 'Speculative decoding Off']);
    expect(fixture.componentInstance.measurement()?.id).toBe(1);
    expect(content.querySelector('section[aria-label="Last confirmed adoption"]')).toBeNull();

    fixture.componentRef.setInput('runs', [run(1), run(2)]);
    fixture.detectChanges();
    expect(fixture.componentInstance.measurement()?.id).toBe(2);
    expect(fixture.componentInstance.deployedRun()?.id).toBe(1);

    fixture.componentInstance.state.update(state => ({
      ...state!, deployment: { ...deployment, series_key: 'new-workload' },
    }));
    fixture.detectChanges();
    expect(fixture.componentInstance.measurement()).toBeNull();
    expect(fixture.componentInstance.deployedRun()).toBeNull();
    expect(fixture.componentInstance.historicalMeasurement()?.id).toBe(2);
    fixture.destroy();
    http.verify();
  });

  it('shows the worker-confirmed cache mode and N-gram details and identifies an incomplete historical run', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Example worker');
    const config = { ...deployment.configuration, speculative_config:
      '{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}' };
    const previous = run(2);
    const previousSettings: Record<string, unknown> = { ...config };
    delete previousSettings['kv_cache_dtype'];
    previous.configuration['serving'] = previousSettings;
    fixture.componentRef.setInput('runs', [previous]);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({
      deployment: { ...deployment, configuration: config, resolved_kv_cache_dtype: 'float16' },
    });
    await Promise.resolve();
    fixture.detectChanges();
    const content: HTMLElement = fixture.nativeElement;
    expect(content.querySelector('.key-parameters')?.textContent).toContain('Auto (float16)');
    expect(content.querySelector('.key-parameters')?.textContent).toContain('N-gram · 3 draft tokens');
    expect(content.querySelector('.serving-settings')?.textContent).toContain('2–5 tokens');
    expect(content.querySelector('.deployment-match')?.textContent).toContain('Benchmark #2 has incomplete settings: KV cache dtype');
    expect(fixture.componentInstance.deployedRun()).toBeNull();

    const complete = run(3);
    complete.configuration['serving'] = config;
    fixture.componentRef.setInput('runs', [previous, complete]);
    fixture.detectChanges();
    expect(content.querySelector('.deployment-match a')?.getAttribute('href')).toContain('benchmark=3');
    fixture.destroy();
    http.verify();
  });

  it('prefers a complete historical match and only names partial runs with corroborating settings', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Example worker');
    const partial = (id: number, serving: Record<string, unknown>) => {
      const row = run(id);
      row.configuration['serving'] = serving;
      return row;
    };
    const legacy = [partial(4, {}), partial(5, { command: 'vllm serve' }), partial(6, { unknown: true })];
    fixture.componentRef.setInput('runs', legacy);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({ deployment });
    await Promise.resolve();
    fixture.detectChanges();
    const caption = () => fixture.nativeElement.querySelector('.deployment-match')?.textContent;
    expect(caption()).toContain('No verified benchmark');

    const candidates = [...legacy, partial(7, { max_num_seqs: 4 }),
      partial(8, { max_num_seqs: 4, max_num_batched_tokens: 2048 }),
      partial(9, { max_num_seqs: 4, max_num_batched_tokens: 2048, kv_cache_dtype: 'fp8' })];
    fixture.componentRef.setInput('runs', candidates);
    fixture.detectChanges();
    expect(caption()).toContain('Benchmark #8 has incomplete settings');

    const historical = run(1);
    historical.configuration['nightly'] = { baseline_id: 1, series_key: 'previous-release' };
    fixture.componentRef.setInput('runs', [...candidates, historical]);
    fixture.detectChanges();
    expect(caption()).toContain('Historical settings match · benchmark #1');
    expect(fixture.componentInstance.incompleteRun()).toBeNull();
    fixture.destroy();
    http.verify();
  });

  it('only probes stale telemetry while the overview and document are visible', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Example worker');
    fixture.componentRef.setInput('runs', []);
    fixture.componentRef.setInput('visible', false);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    const endpoint = '/api/logosdb/model_benchmarks/nightly/status';
    http.expectNone(endpoint);
    fixture.componentRef.setInput('visible', true);
    fixture.detectChanges();
    const pending = http.expectOne(endpoint);
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    try {
      pending.flush({ deployment: { ...deployment, available: false, status: 'stale' } });
      await Promise.resolve();
      http.expectNone(endpoint);
      hidden.mockReturnValue(false);
      document.dispatchEvent(new Event('visibilitychange'));
      http.expectOne(endpoint).flush({ deployment });
      await Promise.resolve();
      http.expectNone(endpoint);
    } finally { hidden.mockRestore(); fixture.destroy(); }
    http.verify();
  });

  it('uses worker telemetry for the status and shows sleeping lane settings separately', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 31);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', []);
    fixture.detectChanges();
    const component = fixture.componentInstance;
    expect(component.workerStatus()).toBe('Checking…');
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({
      deployment: { available: false, maintenance: false, status: 'sleeping', configuration: {},
        configured_settings: { max_num_seqs: 4 } },
    });
    await Promise.resolve();
    fixture.detectChanges();
    expect(fixture.nativeElement.textContent).toContain('Model sleeping');
    const content: HTMLElement = fixture.nativeElement;
    expect(content.querySelector('[aria-label="Worker-configured settings"]')?.textContent).toContain('Max sequences4');
    expect(content.querySelector('[aria-label="Active serving settings"]')).toBeNull();
    const set = (update: Partial<DeploymentSnapshot>) => component.state.update(state => ({
      ...state!, deployment: { ...deployment, ...update },
    }));
    set({ active_replicas: 2 });
    expect(component.workerStatus()).toBe('Serving · 2 replicas');
    set({});
    expect(component.workerStatus()).toBe('Serving');
    set({ maintenance: true });
    expect(component.workerStatus()).toBe('Benchmark maintenance');
    set({ available: false, status: 'offline' });
    expect(component.workerStatus()).toBe('Worker offline');
    set({ available: false });
    expect(component.workerStatus()).toBe('No live status');
    component.error.set(true);
    expect(component.workerStatus()).toBe('Status check failed');
    fixture.destroy();
    http.verify();
  });

  it('keeps current worker settings visible despite a conflicting saved trial and separates temporary settings', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    const variant = run(2);
    variant.configuration['nightly'] = { baseline_id: 1, parameters: { max_num_seqs: 128 }, original: { max_num_seqs: 4 } };
    variant.configuration['serving'] = { ...deployment.configuration, max_num_seqs: 128 };
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', [variant, run(1)]);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({
      deployment: { ...deployment, observed_at: '2026-12-01T10:00:00Z' },
    });
    await Promise.resolve();
    fixture.detectChanges();
    const content: HTMLElement = fixture.nativeElement;
    const active = content.querySelector('[aria-label="Active serving settings"]')!;
    expect(active.querySelector('dd')?.textContent).toBe('4');
    expect(active.closest('details')).toBeNull();
    expect(content.textContent).not.toContain('128');
    expect(content.querySelector('time')?.dateTime).toBe('2026-12-01T10:00:00Z');
    expect(content.querySelector('.deployment-details > h4')?.textContent).toBe('Benchmark history');
    expect(content.querySelector('[aria-label="Benchmark measurement"]')?.closest('details')).toBeNull();

    fixture.componentInstance.state.update(state => ({ ...state!,
      deployment: { ...deployment, maintenance: true, configuration: variant.configuration['serving'] as Record<string, unknown> },
      active_trial: { baseline_id: 1, changes: [{ parameter: 'max_num_seqs', before: 4, after: 128 }] },
    }));
    fixture.detectChanges();
    expect(content.querySelector('[aria-label="Active serving settings"]')).toBeNull();
    expect(content.querySelector('[aria-label="Settings during maintenance"] dd')?.textContent).toBe('128');
    expect(content.querySelector('.trial-changes')?.textContent).toMatch(/Testing against baseline #1.*4.*128/s);
    expect(fixture.componentInstance.deployedRun()).toBeNull();
    fixture.destroy();
    http.verify();
  });

  it('refreshes directly from the selected worker and clears stale or unavailable settings', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 31);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', []);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    const endpoint = '/api/logosdb/model_benchmarks/nightly/status';
    http.expectOne(endpoint).flush({ deployment: { available: false, status: 'stale', maintenance: false, configuration: {} } });
    await Promise.resolve();
    fixture.detectChanges();
    const content: HTMLElement = fixture.nativeElement;
    expect(content.querySelector('[aria-label="Refresh worker status"]')).toBeNull();
    const request = http.expectOne(endpoint);
    expect(request.request.body).toEqual({ model_provider_id: 31, refresh_deployment: true });
    document.dispatchEvent(new Event('visibilitychange'));
    http.expectNone(endpoint);
    request.flush({ deployment: { available: false, status: 'unreachable', maintenance: false, configuration: {} } });
    await Promise.resolve();
    fixture.detectChanges();
    expect(content.querySelector('.key-parameters')).toBeNull();
    expect(content.textContent).toContain('Worker unreachable');
    document.dispatchEvent(new Event('visibilitychange'));
    http.expectOne(endpoint).flush({ deployment: { available: false, status: 'configured', configuration: {},
      configured_settings: { tensor_parallel_size: 2 } } });
    await Promise.resolve();
    fixture.detectChanges();
    expect(content.textContent).toContain('Configured · no active replica');
    expect(content.querySelector('.key-parameters')?.textContent).toContain('Tensor parallel size2');
    expect(content.textContent).not.toContain('Not reported');
    fixture.destroy();
    http.verify();
  });

  it('shows differing replica settings by lane without promoting either to a shared configuration', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', [run(1)]);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({ deployment: { ...deployment, configuration: {},
      active_replicas: 2, mixed_configuration: true, replicas: [
        { lane_id: 'a', configuration: deployment.configuration },
        { lane_id: 'b', configuration: { max_num_seqs: 8 } },
      ] } });
    await Promise.resolve();
    fixture.detectChanges();
    const content: HTMLElement = fixture.nativeElement;
    expect(Array.from(content.querySelectorAll('.reported-settings__group'), group =>
      [group.querySelector('h6')?.textContent, group.querySelector('dd')?.textContent]))
      .toEqual([['Lane a', '4'], ['Lane b', '8']]);
    expect(fixture.componentInstance.deployedRun()).toBeNull();
    fixture.destroy();
    http.verify();
  });

  it('shows per-request warnings for passing trials and keeps historical exclusion reasons', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', [run(1)]);
    fixture.detectChanges();
    const http = TestBed.inject(HttpTestingController);
    const eligible = { benchmark_id: 3, baseline_id: 1, throughput: 29, issues: [], selection_policy: 'end_to_end_latency_v1',
      median_latency_ms: 52916, length_mismatches: 1 };
    const excluded = { benchmark_id: 2, baseline_id: 1, throughput: 31,
      issues: ['4 answer lengths differ by more than 20% from baseline', 'p95 request latency increased from 64876 to 115228 ms'], length_mismatches: 4 };
    http.expectOne('/api/logosdb/model_benchmarks/nightly/status').flush({
      deployment,
      selection: { best_observed: excluded, best_eligible: eligible, comparisons: [excluded, eligible] },
    });
    await Promise.resolve();
    fixture.detectChanges();
    const content: HTMLElement = fixture.nativeElement;
    expect(content.querySelector('.deployment-details > h4')?.textContent).toBe('Benchmark history');
    const warnings = content.querySelector<HTMLButtonElement>('.excluded-runs button')!;
    expect(warnings.getAttribute('aria-expanded')).toBe('false');
    warnings.click();
    fixture.detectChanges();
    expect(warnings.getAttribute('aria-expanded')).toBe('true');
    expect(content.querySelectorAll('.exclusion')).toHaveLength(2);
    const measurements = Array.from(content.querySelectorAll('.selection-measurements'), group =>
      Array.from(group.querySelectorAll('dl > div'), row =>
        [row.querySelector('dt')?.textContent, row.querySelector('dd')?.textContent]));
    expect(measurements).toEqual([
      [['Output', '31.0 tok/s'], ['Median response time', '—']],
      [['Median response time', '52.9 s'], ['Output', '29.0 tok/s']],
    ]);
    expect(content.querySelectorAll('.answer-length-details')).toHaveLength(2);
    expect(content.querySelectorAll('.exclusion')[1].querySelector('.exclusion__reasons')).toBeNull();
    expect(Array.from(content.querySelectorAll('.exclusion__reasons li'), reason => reason.textContent?.trim())).toEqual([
      excluded.issues[0], 'p95 request latency increased from 64.9 s to 115 s',
    ]);
    const details = content.querySelector<HTMLDetailsElement>('.answer-length-details')!;
    expect(details.open).toBe(false);
    http.expectNone(request => request.body.length_comparison_id !== undefined);
    details.open = true;
    details.dispatchEvent(new Event('toggle'));
    const comparison = http.expectOne('/api/logosdb/model_benchmarks/nightly/status');
    expect(comparison.request.body).toEqual({ model_provider_id: 1, length_comparison_id: 2 });
    comparison.flush({ selection: { comparisons: [{ ...excluded, length_changes: [
      { request_number: 1, baseline_tokens: 100, trial_tokens: 72, change_percent: -28 },
      { request_number: 2, baseline_tokens: 100, trial_tokens: 140, change_percent: 40 },
      { request_number: 3, baseline_tokens: 0, trial_tokens: 5, change_percent: null },
      { request_number: 5, baseline_tokens: 50000, trial_tokens: 60001, change_percent: 20.002 },
    ] }] } });
    await Promise.resolve();
    fixture.detectChanges();
    const rows = Array.from(details.querySelectorAll('tbody tr'), entry =>
      Array.from(entry.querySelectorAll('th, td'), cell => cell.textContent?.trim().replace(/\s+/g, ' ')));
    expect(rows).toEqual([
      ['#1', '100', '72', 'Shorter -28.0%'],
      ['#2', '100', '140', 'Longer +40.0%'],
      ['#3', '0', '5', 'Longer Zero baseline'],
      ['#5', '50,000', '60,001', 'Longer +20.002%'],
    ]);
    fixture.destroy();
    http.verify();
  });

  it('deduplicates length detail requests and lets a failed request be retried', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', []);
    fixture.detectChanges();
    const component = fixture.componentInstance;
    const http = TestBed.inject(HttpTestingController);
    const status = '/api/logosdb/model_benchmarks/nightly/status';
    http.expectOne(status).flush({ deployment });
    await Promise.resolve();
    expect(component.comparisonsWithNotes()).toEqual([]);

    const loading = component.loadAnswerLengthDetails(2);
    const request = http.expectOne(status);
    await component.loadAnswerLengthDetails(2);
    http.expectNone(status);
    request.flush({}, { status: 503, statusText: 'Service unavailable' });
    await loading;
    expect(component.answerLengthDetails().get(2)).toBe('error');

    const retry = component.loadAnswerLengthDetails(2);
    http.expectOne(status).flush({ selection: { comparisons: [] } });
    await retry;
    expect(component.answerLengthDetails().get(2)).toEqual([]);
    await component.loadAnswerLengthDetails(2);
    http.expectNone(status);
    fixture.destroy();
    http.verify();
  });

  it('discards a runtime probe and length details that arrive after switching workers', async () => {
    TestBed.configureTestingModule({ providers: [provideHttpClient(), provideHttpClientTesting(), provideRouter([])] });
    const fixture = TestBed.createComponent(DeployedConfiguration);
    fixture.componentRef.setInput('pairId', 1);
    fixture.componentRef.setInput('providerName', 'Worker');
    fixture.componentRef.setInput('runs', []);
    fixture.detectChanges();
    const component = fixture.componentInstance;
    const http = TestBed.inject(HttpTestingController);
    const status = '/api/logosdb/model_benchmarks/nightly/status';
    http.expectOne(status).flush({ deployment: { ...deployment, status: 'stale', available: false } });
    await Promise.resolve();
    const oldProbe = http.expectOne(status);
    expect(oldProbe.request.body).toEqual({ model_provider_id: 1, refresh_deployment: true });

    const oldDetails = component.loadAnswerLengthDetails(2);
    const oldRequest = http.expectOne(status);
    fixture.componentRef.setInput('pairId', 4);
    fixture.detectChanges();
    const newRequest = http.expectOne(status);
    expect(newRequest.request.body).toEqual({ model_provider_id: 4 });
    newRequest.flush({ deployment: { ...deployment, configuration: { max_num_seqs: 24 } } });
    oldProbe.flush({ deployment });
    oldRequest.flush({ selection: { comparisons: [{ benchmark_id: 2, length_changes: [] }] } });
    await oldDetails;
    expect(component.answerLengthDetails().has(2)).toBe(false);
    expect(component.deployment()?.configuration['max_num_seqs']).toBe(24);
    fixture.destroy();
    http.verify();
  });
});

describe('Current deployment measurement', () => {
  it('uses the same names for live and saved changes and omits equivalent cache modes', () => {
    const variant = run(2);
    variant.configuration['nightly'] = { baseline_id: 1,
      parameters: { kv_cache_dtype: 'fp8', speculative_config: '{"method":"mtp","num_speculative_tokens":3}' },
      original: { kv_cache_dtype: 'fp8_e4m3', speculative_config: '' } };
    expect(benchmarkResultRow(variant, [run(1), variant]).changes).toEqual([
      'Speculative decoding: Off → MTP · 3 draft tokens',
    ]);
    expect(displayParameterChange({ parameter: 'speculative_config', before: 'Off', after: '3 draft tokens' }))
      .toMatchObject({ before: 'Off', after: 'MTP · 3 draft tokens' });
    expect(displayParameterChange({ parameter: 'max_num_batched_tokens', before: null, after: 2048 }))
      .toMatchObject({ before: 'Not reported', after: '2048' });
  });

  it('matches captured settings and environment, independently of a historical winner', () => {
    const old = run(1), latest = run(2), other = run(3);
    other.configuration['serving'] = { max_num_seqs: 8 };
    expect(deployedMeasurement(deployment, [old, latest, other])?.id).toBe(2);
    expect(deployedMeasurement({ ...deployment, configuration: { max_num_seqs: 16 } }, [old])).toBeNull();
    expect(deployedMeasurement({ ...deployment, series_key: 'different-worker-version' }, [old])).toBeNull();
    expect(deployedMeasurement({ ...deployment, series_key: 'different-worker-version' }, [old], false)?.id).toBe(1);
  });
  it('does not claim an offline, mixed, temporary or incomplete measurement as deployed performance', () => {
    expect(deployedMeasurement({ ...deployment, available: false }, [run(1)])).toBeNull();
    expect(deployedMeasurement({ ...deployment, maintenance: true }, [run(1)])).toBeNull();
    expect(deployedMeasurement({ ...deployment, mixed_configuration: true }, [run(1)])).toBeNull();
    const customRun = run(1);
    const custom = { ...deployment.configuration, speculative_config: 'custom' };
    customRun.configuration['serving'] = custom;
    expect(deployedMeasurement({ ...deployment, configuration: custom }, [customRun])).toBeNull();
    const incomplete = run(1); incomplete.metrics.request_totals.incomplete = 1;
    expect(deployedMeasurement(deployment, [incomplete])).toBeNull();
  });
  it('shows concrete baseline throughput and zero change for the baseline itself', () => {
    const baseline = run(1), variant = run(2); variant.metrics.aggregate_output_tokens_per_second = 31;
    expect(benchmarkResultRow(baseline, [baseline, variant])).toMatchObject({ before: 29, after: 29, delta: 0, isBaseline: true });
    expect(benchmarkResultRow(variant, [baseline, variant]).delta).toBeCloseTo(6.89655);
    expect(benchmarkResultRow(variant, [variant])).toMatchObject({ before: null, delta: null, comparisonNote: 'Baseline #1 is no longer available' });
  });
});


describe('Manual deployment comparison', () => {
  it('uses the first comparable dataset baseline without inventing a same-round baseline', () => {
    const baseline = run(1), manual = run(2);
    for (const row of [baseline, manual]) {
      row.configuration['tool'] = 'guidellm';
      row.configuration['workload'] = { id: 'frozen', request_count: 1 };
      row.configuration['benchmark'] = { profile: { kind: 'concurrent' }, strategy: { max_concurrency: 4 } };
      row.configuration['measurement'] = { ended_at: row.recorded_at };
    }
    delete manual.configuration['nightly'];
    manual.metrics.aggregate_output_tokens_per_second = 31;
    expect(deployedResult(manual, [baseline, manual])).toMatchObject({ startingBaseline: true, before: 29, baselineId: 1 });
    expect(deployedResult(manual, [baseline, manual]).delta).toBeCloseTo(6.89655);
    const later = { ...baseline, id: 3, configuration: { ...baseline.configuration,
      nightly: { baseline_id: 3 }, measurement: { ended_at: '2026-11-03T00:00:00Z' },
      serving: { ...deployment.configuration, max_model_len: 15360 },
    } };
    expect(deployedResult(manual, [later, manual, baseline])).toMatchObject({ startingBaseline: true, baselineId: 1 });
    expect(deployedResult(manual, [manual])).toMatchObject({ startingBaseline: false, before: null });
    manual.configuration['workload'] = { id: 'other', request_count: 1 };
    expect(deployedResult(manual, [baseline, manual])).toMatchObject({ startingBaseline: false, before: null });
  });
});
