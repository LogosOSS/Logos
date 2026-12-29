import { ComponentFixture, TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap, provideRouter } from '@angular/router';
import { BehaviorSubject } from 'rxjs';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ProviderManagementService } from '../../../core/services/provider-management.service';
import { NodeConfig, NodeInsights, NodeModelInsight } from '../../../shared/models/node-config.model';
import { CALIBRATION_POLL_MS, NodeModel, SETTLE_REREAD_MS } from './node-model';
import { NodeShareDialogComponent } from './node-share-dialog';

const insight = (overrides: Partial<NodeModelInsight> = {}): NodeModelInsight => ({
  model_name: 'org/a',
  reported: true,
  row: true,
  source: 'ui',
  configured: true,
  calibration: {
    status: 'calibrated',
    reason: null,
    context_limit: 32768,
    results: [
      {
        tp: 4,
        active: true,
        base_residency_mb: 41200,
        loaded_vram_mb: 40000,
        measured_kv_mb: 4096,
        kv_min_mb: 1024,
        kv_max_mb: 4096,
        pairs: [
          { kv_mb: 1024, max_model_len: 5440, measured: true },
          { kv_mb: 4096, max_model_len: 32768, measured: true },
        ],
        cold_load_time_s: 54.6,
        wake_from_sleep_time_s: 1.3,
        enforce_eager: true,
      },
    ],
  },
  benchmark: null,
  calibrating: false,
  ...overrides,
});

const insights = (models: NodeModelInsight[], online = true): NodeInsights => ({
  provider_id: 4,
  worker: { online, calibrating: false, supports_actions: {}, config_revision: 3 },
  gpus: [],
  models,
});

const config: NodeConfig = {
  provider_id: 4,
  revision: 3,
  yaml_imported: true,
  entries: [
    {
      model_name: 'org/a',
      capability: { tensor_parallel_size: 4, kv_cache_memory_bytes: '4G', min_context_fraction: 1 },
      overrides: { max_model_len: 32768, quantization: 'awq' },
    },
  ],
};

describe('NodeModel', () => {
  let fixture: ComponentFixture<NodeModel>;
  let service: Record<string, ReturnType<typeof vi.fn>>;
  let query: BehaviorSubject<ReturnType<typeof convertToParamMap>>;

  const create = async (model: string | null = 'org/a'): Promise<HTMLElement> => {
    query = new BehaviorSubject(convertToParamMap(model ? { model } : {}));
    TestBed.configureTestingModule({
      imports: [NodeModel],
      providers: [
        provideRouter([]),
        { provide: ProviderManagementService, useValue: service },
        {
          provide: ActivatedRoute,
          useValue: { paramMap: new BehaviorSubject(convertToParamMap({ providerId: '4' })), queryParamMap: query },
        },
      ],
    });
    fixture = TestBed.createComponent(NodeModel);
    fixture.detectChanges();
    await settle();
    return fixture.nativeElement as HTMLElement;
  };

  /** The page loads three requests at once; let them and the render finish. */
  const settle = async (): Promise<void> => {
    await fixture.whenStable();
    await new Promise((resolve) => setTimeout(resolve, 0));
    fixture.detectChanges();
  };

  beforeEach(() => {
    TestBed.resetTestingModule();
    service = {
      getNodeConfig: vi.fn().mockResolvedValue(config),
      getNodeInsights: vi.fn().mockResolvedValue(insights([insight()])),
      getProviders: vi.fn().mockResolvedValue([{ id: 4, name: 'hochbruegge' }]),
      replaceNodeConfig: vi.fn().mockResolvedValue({ provider_id: 4, config_revision: 4 }),
      calibrateModel: vi.fn().mockResolvedValue({ count: 1, message: 'started' }),
      stopCalibration: vi.fn().mockResolvedValue({ was_active: true, current_model: 'org/a' }),
      restartLane: vi.fn().mockResolvedValue({ restarted: true }),
    };
  });

  /** The value a lane reports for a label, or 'Not reported', one entry per lane. */
  function reports(root: HTMLElement, label: string): string[] {
    return Array.from(root.querySelectorAll('.lane-report'), lane => {
      const row = [...lane.querySelectorAll('dt')].find(term => term.textContent === label);
      if (row) return row.nextElementSibling!.querySelector('strong')!.textContent!.trim();
      expect([...lane.querySelectorAll('.missing-values li')].some(item => item.textContent?.startsWith(label))).toBe(true);
      return 'Not reported';
    });
  }

  it('links to the performance of the model on the same worker', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight({ model_id: 9 })]));
    const root = await create();
    expect(root.querySelector('.model-links a:last-child')?.getAttribute('href')).toBe('/models/9/details?tab=performance&worker=4');
    expect(root.textContent).toContain('View performance');
  });

  it('shows no performance link for a model outside the catalog', async () => {
    const root = await create();
    expect(root.querySelectorAll('.model-links a')).toHaveLength(1);
  });

  it('restarts a differing lane in place after the admin confirms', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2, max_num_seqs: 4, gpu_devices: [0] } },
      ] },
    })]));
    const root = await create();
    const button = root.querySelector('.lane-report button') as HTMLButtonElement;
    expect(button.textContent).toContain('Restart with config');
    button.click();
    fixture.detectChanges();
    expect(fixture.componentInstance.reloadAsk()).toBe('a');
    expect(service['restartLane']).not.toHaveBeenCalled();

    // The lane reports its old values until the third look, then the saved ones.
    const differing = insights([insight({
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2, max_num_seqs: 4, gpu_devices: [0] } },
      ] },
    })]);
    let looks = 0;
    const matching = insights([insight({
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 4, max_model_len: 32768, quantization: 'awq', gpu_devices: [0, 1, 2, 3] } },
      ] },
    })]);
    service['getNodeInsights'].mockImplementation(async () => (++looks < 3 ? differing : matching));
    let release!: () => void;
    let waits = 0;
    const page = fixture.componentInstance;
    page['pause'] = () => {
      waits++;
      return waits === 1 ? new Promise<void>((resolve) => (release = resolve)) : Promise.resolve();
    };

    const pending = page.reloadLane();
    await settle();
    expect(service['restartLane']).toHaveBeenCalledWith(4, 'a');
    // The restart was accepted, the lane has not loaded: the button is disabled and shows the loading state.
    expect(page.reloadingLane()).toBe('a');
    expect(page.notice()?.title).toBe('Lane restarting');
    const busy = root.querySelector('.lane-report button') as HTMLButtonElement;
    expect(busy.disabled).toBe(true);
    expect(busy.textContent).toContain('Restarting…');
    expect(busy.querySelector('.pi-spin')).not.toBeNull();

    release();
    await pending;
    // Once the lane reports the saved values the page loads again and the button is gone.
    expect(page.notice()?.title).toBe('Lane restarted');
    expect(page.reloadingLane()).toBeNull();
    expect(service['getNodeConfig'].mock.calls.length).toBeGreaterThanOrEqual(2);
    await settle();
    expect(root.querySelector('.lane-report button')).toBeNull();
    // Two looks with the old values, one with the saved ones, and the reload of the page.
    expect(looks).toBe(4);
  });

  it('stops waiting for a restarted lane that does not report the saved values and says so', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2, max_num_seqs: 4, gpu_devices: [0] } },
      ] },
    })]));
    await create();
    const page = fixture.componentInstance;
    let now = 0;
    vi.spyOn(Date, 'now').mockImplementation(() => (now += 120_000));
    page['pause'] = () => Promise.resolve();
    page.reloadAsk.set('a');

    await page.reloadLane();

    expect(page.notice()?.title).toBe('Lane still starting');
    expect(page.reloadingLane()).toBeNull();
    vi.restoreAllMocks();
  });

  it('says why a lane was not restarted and keeps the page usable', async () => {
    service['restartLane'].mockRejectedValue({ status: 409, error: { error: 'Worker is calibrating. The lane was not restarted.' } });
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2, max_num_seqs: 4, gpu_devices: [0] } },
      ] },
    })]));
    await create();
    fixture.componentInstance.reloadAsk.set('a');

    await fixture.componentInstance.reloadLane();

    expect(fixture.componentInstance.notice()).toEqual({ title: 'Lane not restarted', text: 'Worker is calibrating. The lane was not restarted.' });
    expect(fixture.componentInstance.reloadingLane()).toBeNull();
  });

  it('frees the restart buttons of the next model when the page moves on during a restart', async () => {
    let finish!: () => void;
    service['restartLane'].mockReturnValue(new Promise<{ restarted: boolean }>((resolve) => (finish = () => resolve({ restarted: true }))));
    service['getNodeConfig'].mockResolvedValue({ ...config, entries: [config.entries[0], { ...config.entries[0], model_name: 'org/b' }] });
    service['getNodeInsights'].mockImplementation(async () => insights(['org/a', 'org/b'].map((name) => insight({
      model_name: name,
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2, max_num_seqs: 4, gpu_devices: [0] } },
      ] },
    }))));
    const root = await create();
    const page = fixture.componentInstance;
    page.reloadAsk.set('a');
    const pending = page.reloadLane();
    expect(page.reloadingLane()).toBe('a');

    query.next(convertToParamMap({ model: 'org/b' }));
    await settle();
    await settle();
    // The restart of the model left goes on; it must not keep this page busy or leave a question open.
    expect(page.reloadingLane()).toBeNull();
    expect(page.reloadAsk()).toBeNull();
    expect((root.querySelector('.lane-report button') as HTMLButtonElement).disabled).toBe(false);

    finish();
    await pending;
    expect(page.reloadingLane()).toBeNull();
    expect(page.notice()).toBeNull();
  });

  it('shows no restart button for a lane that matches the configuration', async () => {
    const root = await create();
    expect(root.querySelector('.lane-report button')).toBeNull();
  });

  it('shows each running lane in one row and compares it with the saved settings', async () => {
    service['getNodeConfig'].mockResolvedValue({ ...config, entries: [{
      model_name: 'org/a', capability: { gpu_devices: '0,1' },
      overrides: { max_model_len: 4096, kv_cache_dtype: 'fp8', extra_args: ['--max-num-seqs=8', '--kv-cache-dtype', 'auto', '-pp=2', '--no-enable-prefix-caching'] },
    }] });
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      configured: false,
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2, kv_cache_memory: '2G', max_num_seqs: 4, kv_cache_dtype: 'auto', gpu_devices: [0] }, resolved_kv_cache_dtype: 'fp8' },
        { lane_id: 'b', configuration: { tensor_parallel_size: 1, kv_cache_memory_bytes: 1073741824, max_model_len: 2048, max_num_seqs: 8, gpu_devices: [1] } },
      ] },
    })]));
    const root = await create();
    const lanes = root.querySelectorAll('.lane-report');
    expect(Array.from(lanes, lane => lane.querySelector('.lane-title b')!.textContent)).toEqual(['GPU 0', 'GPU 1']);
    expect(Array.from(lanes, lane => lane.querySelector('.lane-id')!.textContent)).toEqual(['a', 'b']);
    expect(Array.from(lanes, lane => lane.querySelector('.lane-state')!.textContent)).toEqual(['Differs from config', 'Differs from config']);
    expect(Array.from(lanes[0].querySelectorAll('.lane-value'), value => value.textContent)).toEqual(['TP 2', '2 GB', '4 req']);
    expect(lanes[0].querySelector('.lane-value--diff')?.textContent).toBe('4 req');
    expect(lanes[0].querySelector('.lane-more[data-visible="3"]')).toBeNull();
    expect(lanes[0].querySelector('.lane-more--diff[data-visible="2"]')?.textContent).toBe('+1');
    expect(Array.from(lanes[0].querySelectorAll('.lane-diff small'), note => note.textContent)).toEqual(['Config: 8']);
    expect(Array.from(lanes[1].querySelectorAll('.lane-diff small'), note => note.textContent)).toEqual(['Config: 4,096 tokens']);
    expect(root.querySelector('#lanes-title + .count')?.textContent).toContain('2 active lanes · 2 differ from config');
    expect(reports(root, 'Tensor parallel size')).toEqual(['2', '1']);
    expect(reports(root, 'KV cache per GPU')).toEqual(['2 GB', '1 GB']);
    expect(reports(root, 'Max. context length')).toEqual(['Not reported', '2,048 tokens']);
    expect(reports(root, 'Max sequences')).toEqual(['4', '8']);
    expect(reports(root, 'KV cache dtype')).toEqual(['fp8', 'Not reported']);
    expect(reports(root, 'Prefix caching')).toEqual(['Not reported', 'Not reported']);
  });

  it('titles a lane with the GPUs it occupies and falls back to the lane name', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { tensor_parallel_size: 2 }, occupied_gpu_devices: '1,2' },
        { lane_id: 'b', configuration: { tensor_parallel_size: 1 }, occupied_gpu_devices: '3' },
        { lane_id: 'c', configuration: { tensor_parallel_size: 1 } },
      ] },
    })]));
    const root = await create();
    const titles = Array.from(root.querySelectorAll('.lane-report'), lane => [
      lane.querySelector('.lane-title b')!.textContent, lane.querySelector('.lane-id')?.textContent ?? null,
    ]);
    expect(titles).toEqual([['GPUs 1, 2', 'a'], ['GPU 3', 'b'], ['c', null]]);
  });

  it('compares equivalent engine spellings and device allowlists without reporting drift', async () => {
    service['getNodeConfig'].mockResolvedValue({ ...config, entries: [{
      model_name: 'org/a', capability: { gpu_devices: '0,1' },
      overrides: { kv_cache_dtype: 'fp8_e4m3', dtype: 'half', gpu_memory_utilization: '0.8', hf_overrides: { b: 2, a: 1 } },
    }] });
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      deployment: { status: 'active', replicas: [
        { lane_id: 'a', configuration: { kv_cache_dtype: 'fp8', dtype: 'float16', gpu_devices: [1], gpu_memory_utilization: 0.8, hf_overrides: { a: 1, b: 2 } } },
        { lane_id: 'b', configuration: { kv_cache_dtype: 'auto', dtype: 'bfloat16', gpu_devices: [2] } },
      ] },
    })]));
    const root = await create();
    const states = Array.from(root.querySelectorAll('.lane-state'), state => state.textContent);
    expect(states).toEqual(['No differences reported', 'Differs from config']);
  });

  it('treats a redacted speculative configuration as unknown', async () => {
    service['getNodeConfig'].mockResolvedValue({
      ...config, entries: [{ model_name: 'org/a', capability: {}, overrides: {
        speculative_config: '{"method":"mtp","num_speculative_tokens":2}',
      } }],
    });
    service['getNodeInsights'].mockResolvedValue(insights([insight({
      deployment: { status: 'active', replicas: [{ lane_id: 'a', configuration: { speculative_config: 'custom' } }] },
    })]));
    const root = await create();
    expect(reports(root, 'Speculative decoding')).toEqual(['Not reported']);
    expect(root.querySelector('.lane-diff')).toBeNull();
  });

  it('says why no lane is shown', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight({ deployment: { status: 'configured', replicas: [] } })]));
    const root = await create();
    expect(root.querySelector('[aria-labelledby="lanes-title"]')!.textContent).toContain('No active lane');
    expect(root.querySelector('.lane-report')).toBeNull();
  });

  it('shows the placement and the measured values of the model', async () => {
    const root = await create();

    expect(root.querySelector('h1')?.textContent).toContain('org/a');
    expect(root.textContent).toContain('hochbruegge');
    expect(root.textContent).toContain('TP 4');
    expect(root.textContent).toContain('4 GB');
    expect(root.textContent).toContain('32768');
    expect(root.textContent).toContain('tokens');
    expect(root.textContent).not.toContain('Measured by calibration');
    // The measured 41.2 GB include 4 GB of KV cache on each of 4 GPUs, the same as chosen: nothing changes.
    expect(root.textContent).toContain('40.2 GB');
    expect(root.textContent).toContain('GPU memory');
    expect(root.textContent).toContain('~33k tokens');
    expect(root.textContent).toContain('55 s');
    expect(root.textContent).toContain('wake from sleep 1 s');
    expect(root.querySelectorAll('[role="radio"]').length).toBe(1);
    expect(root.textContent).toContain('Calibrated');
    expect(root.textContent).toContain('Placement');
    expect(root.textContent).toContain('Set');
    expect(root.textContent).toContain('Online');
  });

  it('lists what the entry sets besides the placement', async () => {
    const root = await create();

    expect(root.textContent).toContain('Advanced settings');
    expect(root.textContent).toContain('quantization');
    expect(root.textContent).toContain('min_context_fraction');
    expect(root.textContent).not.toContain('kv_cache_memory_bytes');
  });

  it('shows a model without a placement as not configured yet', async () => {
    service['getNodeConfig'].mockResolvedValue({ ...config, entries: [] });
    service['getNodeInsights'].mockResolvedValue(
      insights([insight({ row: false, configured: false, calibration: { status: 'not_calibrated', reason: null, results: [] } })]),
    );
    const root = await create();

    expect(root.textContent).toContain('Not calibrated yet');
    expect(root.textContent).toContain('chosen after calibration');
    expect(root.textContent).not.toContain('Measured by calibration');
    expect(root.querySelector('#cfg-title')).toBeNull();
  });

  it('tells a calibrated model without a placement to configure it', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false })]));
    const root = await create();

    expect(root.textContent).toContain('The worker chooses TP, KV cache and context itself');
  });

  it('says what the worker chose for a model without a placement that a lane runs', async () => {
    const running = { tensor_parallel_size: 1, kv_cache_memory_bytes: '3G', max_model_len: 16368 };
    service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false, running })]));
    const root = await create();

    const tiles = Array.from(root.querySelectorAll('.running-title ~ .tiles .tile')).map((t) => t.textContent);
    expect(root.textContent).toContain('Running now');
    expect(root.textContent).not.toContain('No lane holds this model');
    expect(root.textContent).not.toContain('Running settings');
    expect(tiles).toEqual([
      expect.stringContaining('TP 1'),
      expect.stringContaining('3 GB'),
      expect.stringContaining('16,368 tokens')]);

    service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false, running: null })]));
    TestBed.resetTestingModule();
    const without = await create();
    expect(without.textContent).not.toContain('Running now');
    expect(without.textContent).toContain('No lane holds this model right now');
  });

  it('lists the settings besides the placement that a lane runs a model with', async () => {
    service['getNodeInsights'].mockResolvedValue(
      insights([
        insight({
          configured: false,
          running: { tensor_parallel_size: 1, kv_cache_memory_bytes: '3G', max_model_len: 16368 },
          running_settings: { max_num_seqs: 20, quantization: 'awq' },
        }),
      ]),
    );
    const root = await create();

    const card = root.querySelector('[aria-labelledby="run-title"]')!;
    expect(card.querySelector('h2')!.textContent).toContain('Running settings');
    expect(card.textContent).toContain('2 in use');
    const rows = Array.from(card.querySelectorAll('.facts > div')).map((r) => [r.querySelector('dt')?.textContent, r.querySelector('dd')?.textContent,
    ]);
    expect(rows).toEqual([
      ['max_num_seqs', '20'],
      ['quantization', 'awq'],
    ]);
  });

  it('shows what the worker will choose for an automatic model that no lane holds', async () => {
    const expected = { tensor_parallel_size: 1, kv_cache_memory_bytes: '3072M', max_model_len: 16368, kv_min_mb: 1024 };
    service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false, running: null, expected })]));
    const root = await create();

    expect(root.textContent).toContain('Expected when loaded');
    expect(root.textContent).toContain('down to 1 GB');
    const tiles = Array.from(root.querySelectorAll('.running-title ~ .tiles .tile')).map((t) => t.textContent);
    expect(tiles).toEqual([
      expect.stringContaining('TP 1'),
      expect.stringContaining('3 GB'),
      expect.stringContaining('16,368 tokens')]);

    // A lane that holds the model wins: its values are what the model runs with.
    TestBed.resetTestingModule();
    const running = { tensor_parallel_size: 1, kv_cache_memory_bytes: '2G', max_model_len: 10896 };
    service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false, running, expected })]));
    const loaded = await create();
    expect(loaded.textContent).toContain('Running now');
    expect(loaded.textContent).not.toContain('Expected when loaded');
  });

  it('warns when the worker is offline', async () => {
    service['getNodeInsights'].mockResolvedValue(insights([insight()], false));
    const root = await create();

    expect(root.textContent).toContain('Worker offline');
    expect(root.textContent).toContain('cannot be edited');
  });

  it('points out a benchmark that placed the model differently', async () => {
    const best = { benchmark_id: 7, throughput: 52.3, settings: { tensor_parallel_size: 2, max_model_len: 16384 }, recorded_at: null };
    service['getNodeInsights'].mockResolvedValue(
      insights([
        insight({
          benchmark: {
            best_eligible: best,
            best_observed: best,
            current: { tensor_parallel_size: 4, max_model_len: 32768 },
            eligible_for_comparison: true,
          },
        }),
      ]),
    );
    const root = await create();

    expect(root.textContent).toContain('Recommendation not in use');
    expect(root.textContent).toContain('TP 2 · context 16384');
    expect(root.textContent).toContain('52.3 tok/s');
    expect(root.textContent).toContain('Best benchmark at TP 2');
  });

  it('shows no recommendation when the model already runs as the benchmark placed it', async () => {
    const best = { benchmark_id: 7, throughput: 52.3, settings: { tensor_parallel_size: 4 }, recorded_at: null };
    service['getNodeInsights'].mockResolvedValue(
      insights([
        insight({
          benchmark: { best_eligible: best, best_observed: best, current: { tensor_parallel_size: 4 }, eligible_for_comparison: true },
        }),
      ]),
    );
    const root = await create();

    expect(root.textContent).not.toContain('Recommendation not in use');
    expect(root.textContent).toContain('Best benchmark');
  });

  it('says so when the node does not know the model', async () => {
    service['getNodeConfig'].mockResolvedValue({ ...config, entries: [] });
    service['getNodeInsights'].mockResolvedValue(insights([]));
    const root = await create();

    expect(root.textContent).toContain('This node does not know this model.');
  });

  it('shows the error and loads again on retry', async () => {
    service['getNodeConfig'].mockRejectedValueOnce({ error: { error: 'Provider 4 not found' } });
    const root = await create();
    expect(root.textContent).toContain('Provider 4 not found');

    root.querySelector<HTMLButtonElement>('button.retry')!.click();
    await settle();

    expect(service['getNodeConfig']).toHaveBeenCalledTimes(2);
    expect(root.textContent).toContain('Configuration');
  });

  it('needs a model in the address', async () => {
    const root = await create(null);

    expect(root.textContent).toContain('This page needs a node and a model.');
    expect(service['getNodeConfig']).not.toHaveBeenCalled();
  });

  it('reloads when the model in the address changes', async () => {
    await create();
    query.next(convertToParamMap({ model: 'org/other' }));
    await settle();

    expect(service['getNodeConfig']).toHaveBeenCalledTimes(2);
  });

  it('names the node by its id when it is not in the provider list', async () => {
    service['getProviders'].mockResolvedValue([]);
    const root = await create();

    expect(root.textContent).toContain('Node 4');
  });

  describe('sharing the configuration', () => {
    const node = (over: Record<string, unknown> = {}) => ({
      provider_id: 8, name: 'Node 8', online: true, state: 'available', status: 'fits', reason: '', reserved: false, has_own_config: false, calibration: 'not_calibrated', ...over,
    });
    const shares = (nodes: unknown[], proven = true) => ({
      provider_id: 4, model: 'org/a', proven, reason: proven ? '' : 'The model has no successful calibration.',
      proof: { platform: 'cuda', tensor_parallel_size: 2, kv_cache_mb: 4096 }, nodes,
    });
    const buttons = (root: HTMLElement) => Array.from(root.querySelectorAll('.head button')).map((b) => b.textContent!.trim());

    beforeEach(() => {
      service['getNodeShares'] = vi.fn().mockResolvedValue(shares([node()]));
      service['addNodeShares'] = vi.fn().mockResolvedValue({ results: [{ provider_id: 8, ok: true }] });
      service['removeNodeShare'] = vi.fn().mockResolvedValue({});
      service['applyNodeShares'] = vi.fn().mockResolvedValue({ results: [{ provider_id: 9, ok: true }] });
    });

    const dialog = (root: HTMLElement) => root.ownerDocument.body.querySelector('.share-dialog') as HTMLElement;
    const openShare = async (): Promise<HTMLElement> => {
      const root = await create();
      Array.from(root.querySelectorAll<HTMLElement>('.head button')).find((b) => b.textContent!.includes('Share config'))!.click();
      fixture.detectChanges();
      await settle();
      fixture.detectChanges();
      return root;
    };

    it('offers Share config instead of copying and pasting', async () => {
      const root = await create();

      expect(buttons(root)).toContain('Share config');
      expect(buttons(root).join(' ')).not.toMatch(/Copy config|Paste config/);
    });

    it('lists the nodes with their state and adds one', async () => {
      service['getNodeShares'].mockResolvedValueOnce(shares([node(), node({ provider_id: 9, name: 'Node 9', state: 'shared' })]));
      const root = await openShare();

      expect(service['getNodeShares']).toHaveBeenCalledWith(4, 'org/a');
      const text = dialog(root).textContent!;
      expect(text).toContain('Node 8');
      expect(text).toContain('Node 9');
      expect(text).toContain('Shared');

      Array.from(dialog(root).querySelectorAll<HTMLElement>('.share-row button')).find((b) => b.textContent!.includes('Add'))!.click();
      await settle();
      expect(service['addNodeShares']).toHaveBeenCalledWith(4, 'org/a', [8]);
    });

    it('shows the calibration of the model behind a node that took the configuration, and no offline label', async () => {
      service['getNodeShares'].mockResolvedValue(
        shares([
          node({ provider_id: 8, name: 'Node 8', state: 'shared', calibration: 'calibrated' }),
          node({ provider_id: 9, name: 'Node 9', state: 'shared', calibration: 'not_calibrated', online: false }),
          node({ provider_id: 10, name: 'Node 10', state: 'pending', online: false }),
        ]),
      );
      const root = await openShare();

      const rows = Array.from(dialog(root).querySelectorAll('.share-row'));
      expect(rows[0].querySelector('.share-calibration')!.textContent!.trim()).toBe('Calibrated');
      expect(rows[1].querySelector('.share-calibration')!.textContent!.trim()).toBe('Not calibrated');
      expect(rows[2].querySelector('.share-calibration')).toBeNull();
      expect(dialog(root).textContent).not.toContain('Offline');
    });

    it('warns about a node with too few GPUs but still lets the admin add it', async () => {
      service['getNodeShares'].mockResolvedValue(
        shares([node({ status: 'too_few_gpus', reason: 'The calibration needed 2 GPUs and the node has 1.' })]),
      );
      const root = await openShare();

      expect(dialog(root).querySelector('.share-warning')!.textContent).toContain('needed 2 GPUs');
      expect(dialog(root).querySelector<HTMLButtonElement>('.share-row button')!.disabled).toBe(false);
    });

    it('shows why Logos removed a node that refused the configuration, and lets the admin add it again', async () => {
      service['getNodeShares'].mockResolvedValue(shares([node({ state: 'excluded', last_error: 'The worker refused the settings.' })]));
      const root = await openShare();

      expect(dialog(root).querySelector('.share-warning')!.textContent).toContain('The worker rejected the config. The worker refused the settings.');
      expect(dialog(root).querySelector('.share-state')!.textContent).toContain('Failed');
      expect(dialog(root).querySelector<HTMLButtonElement>('.share-row button')!.disabled).toBe(false);
    });

    it('says in a note why a node is not shared', async () => {
      service['getNodeShares'].mockResolvedValue(
        shares([
          node({ provider_id: 1, state: 'pending', online: false }),
          node({ provider_id: 2, reserved: true }),
          node({ provider_id: 3, has_own_config: true }),
          node({ provider_id: 4, state: 'excluded' }),
        ]),
      );
      const root = await openShare();

      const rows = Array.from(dialog(root).querySelectorAll('.share-row'));
      const text = (i: number) => rows[i].querySelector('.share-warning')!.textContent;
      expect(text(0)).toContain('Shared automatically when the node comes online.');
      expect(text(1)).toContain('The worker is reserved.');
      expect(text(2)).toContain('This node has its own configuration.');
      expect(text(3)).toContain('removed');
      expect(rows.every((r) => r.querySelector('.share-state')!.textContent!.includes('Not shared'))).toBe(true);
    });

    describe('removing a node disconnects the model from it', () => {
      const dialogOf = () => fixture.debugElement.query((d) => d.componentInstance instanceof NodeShareDialogComponent).componentInstance as NodeShareDialogComponent;
      const removeButton = (root: HTMLElement, i = 0) =>
        Array.from(dialog(root).querySelectorAll('.share-row'))[i].querySelector<HTMLButtonElement>('button')!;

      it('asks before it removes a node that took the configuration', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, name: 'Node 9', state: 'shared' })]));
        const root = await openShare();

        removeButton(root).click();
        fixture.detectChanges();

        expect(dialogOf().removeAsk()?.provider_id).toBe(9);
        expect(service['removeNodeShare']).not.toHaveBeenCalled();
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
      });

      it('removes the node and disconnects the model in one request', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, name: 'Node 9', state: 'shared' })]));
        await openShare();
        service['getNodeConfig'].mockClear();
        const dlg = dialogOf();
        dlg.model = config.entries[0].model_name;

        dlg.removeAsk.set(dlg.shares()!.nodes[0]);
        await dlg.confirmRemove();

        expect(service['removeNodeShare']).toHaveBeenCalledWith(4, config.entries[0].model_name, 9, true);
        expect(service['getNodeConfig']).not.toHaveBeenCalled();
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
      });

      it('removes a node that only waits without asking, and leaves it to the server whether a configuration is there to delete', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ state: 'pending' })]));
        const root = await openShare();

        removeButton(root).click();
        await settle();

        expect(service['removeNodeShare']).toHaveBeenCalledWith(4, 'org/a', 8, true);
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
      });

      it('shows the reason when the model could not be disconnected', async () => {
        service['removeNodeShare'].mockRejectedValue({ error: { error: 'The model could not be disconnected from the node: refused' } });
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, name: 'Node 9', state: 'shared' })]));
        await openShare();
        const dlg = dialogOf();

        dlg.removeAsk.set(dlg.shares()!.nodes[0]);
        await dlg.confirmRemove();

        expect(dlg.failure()).toContain('could not be disconnected');
      });

      it('does not remove a node that shares the configuration while its worker is offline', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, state: 'shared', online: false })]));
        const root = await openShare();

        expect(removeButton(root).disabled).toBe(true);
      });
    });

    it('does not offer an offline node', async () => {
      service['getNodeShares'].mockResolvedValue(shares([node({ online: false })]));
      const root = await openShare();

      expect(dialog(root).querySelector<HTMLButtonElement>('.share-row button')!.disabled).toBe(true);
    });

    it('says why a model cannot be shared yet', async () => {
      service['getNodeShares'].mockResolvedValue(shares([], false));
      const root = await openShare();

      expect(dialog(root).textContent).toContain('cannot be shared with more nodes yet');
    });

    it('still lists the nodes that took the configuration when the source cannot share with more nodes', async () => {
      service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, name: 'Node 9', state: 'shared' })], false));
      const root = await openShare();

      expect(dialog(root).textContent).toContain('cannot be shared with more nodes yet');
      expect(dialog(root).querySelectorAll('.share-row')).toHaveLength(1);
    });

    it('shows the nodes of the model that is open, even if the list of the model before arrives last', async () => {
      let late: (value: unknown) => void = () => undefined;
      service['getNodeShares'].mockReset();
      service['getNodeShares']
        .mockReturnValueOnce(new Promise((resolve) => (late = resolve)))
        .mockResolvedValue({ ...shares([node({ provider_id: 12, name: 'Node of b' })]), model: 'org/b' });
      const root = await openShare();

      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();
      late(shares([node({ provider_id: 11, name: 'Node of a' })]));
      await settle();
      fixture.detectChanges();

      expect(dialog(root).textContent).toContain('Node of b');
      expect(dialog(root).textContent).not.toContain('Node of a');
      Array.from(dialog(root).querySelectorAll<HTMLElement>('.share-row button')).find((b) => b.textContent!.includes('Add'))!.click();
      await settle();
      expect(service['addNodeShares']).toHaveBeenCalledWith(4, 'org/b', [12]);
    });

    it('drops the question about removing a node when the dialog moves to another model', async () => {
      service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, name: 'Node 9', state: 'shared' })]));
      const root = await openShare();
      Array.from(dialog(root).querySelectorAll<HTMLElement>('.share-row button')).find((b) => b.textContent!.includes('Remove'))!.click();
      fixture.detectChanges();

      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();

      const component = fixture.debugElement.query((e) => e.name === 'app-node-share-dialog').componentInstance;
      expect(component.removeAsk()).toBeNull();
      expect(service['removeNodeShare']).not.toHaveBeenCalled();
    });

    it('shows the error of a node that did not take the configuration', async () => {
      service['addNodeShares'].mockResolvedValue({ results: [{ provider_id: 8, ok: false, error: 'The worker of this node is not connected.' }] });
      const root = await openShare();

      Array.from(dialog(root).querySelectorAll<HTMLElement>('.share-row button')).find((b) => b.textContent!.includes('Add'))!.click();
      await settle();

      expect(dialog(root).textContent).toContain('not connected');
    });

    describe('after a save', () => {
      const saveWith = async (settings: Record<string, unknown>): Promise<void> => {
        await create();
        const page = fixture.componentInstance;
        const entry = config.entries[0];
        const next = { ...entry, overrides: { ...entry.overrides, ...settings } };
        await page['askToUpdateShares']({ page: page['pageKey'](), id: 4, model: 'org/a' }, entry, next);
      };

      it('asks whether the shared nodes follow when a shared setting changed', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, state: 'shared' })]));
        await saveWith({ quantization: 'fp8' });

        expect(fixture.componentInstance.shareUpdateAsk()).toBe(true);
        await fixture.componentInstance.updateShares();
        expect(service['applyNodeShares']).toHaveBeenCalledWith(4, 'org/a');
        expect(fixture.componentInstance.notice()?.title).toBe('Shared nodes updated');
      });

      it('does not update the nodes of a page that the admin left after the question was asked', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, state: 'shared' })]));
        await saveWith({ quantization: 'fp8' });
        expect(fixture.componentInstance.shareUpdateAsk()).toBe(true);

        query.next(convertToParamMap({ model: 'org/b' }));
        await settle();

        expect(fixture.componentInstance.shareUpdateAsk()).toBe(false);
        await fixture.componentInstance.updateShares();
        expect(service['applyNodeShares']).not.toHaveBeenCalled();
      });

      it('does not ask about the nodes of a save when the admin opened another model meanwhile', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, state: 'shared' })]));
        await create();
        const page = fixture.componentInstance;
        const asking = vi.spyOn(page as never, 'askToUpdateShares' as never);
        page.startEdit();
        page.setKv(2);
        let finish: (value: unknown) => void = () => undefined;
        service['replaceNodeConfig'].mockReturnValue(new Promise((resolve) => (finish = resolve)));

        const saving = page.save();
        query.next(convertToParamMap({ model: 'org/b' }));
        await settle();
        finish({ provider_id: 4, config_revision: 4 });
        await saving;
        await settle();

        expect(asking).not.toHaveBeenCalled();
        expect(page.shareUpdateAsk()).toBe(false);
      });

      it('never asks for a change of TP, KV cache or context length', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, state: 'shared' })]));
        await saveWith({ max_model_len: 4096 });

        expect(fixture.componentInstance.shareUpdateAsk()).toBe(false);
        expect(service['getNodeShares']).not.toHaveBeenCalled();
      });

      it('does not ask if no node took the configuration', async () => {
        service['getNodeShares'].mockResolvedValue(shares([node(), node({ provider_id: 9, state: 'excluded' })]));
        await saveWith({ quantization: 'fp8' });

        expect(fixture.componentInstance.shareUpdateAsk()).toBe(false);
      });

      it('reports the nodes that did not follow', async () => {
        service['applyNodeShares'].mockResolvedValue({ results: [{ provider_id: 9, ok: false, error: 'The worker of this node is not connected.' }] });
        service['getNodeShares'].mockResolvedValue(shares([node({ provider_id: 9, state: 'shared' })]));
        await saveWith({ quantization: 'fp8' });

        await fixture.componentInstance.updateShares();

        expect(fixture.componentInstance.notice()?.title).toBe('Some nodes were not updated');
      });
    });
  });

  describe('editing', () => {
    const click = (root: HTMLElement, selector: string): void => root.querySelector<HTMLElement>(selector)!.click();
    const edit = async (): Promise<HTMLElement> => {
      const root = await create();
      click(root, '.head button.btn-primary');
      fixture.detectChanges();
      return root;
    };
    const page = (): NodeModel => fixture.componentInstance;

    it('starts from the stored placement and keeps Save off until something changes', async () => {
      const root = await edit();

      expect(page().draft()).toEqual({ tp: 4, kvGb: 4, ctx: 32768 });
      expect(root.textContent).toContain('Editing');
      expect(root.querySelector<HTMLButtonElement>('.savebar .btn-primary')!.disabled).toBe(true);
      expect(root.textContent).toContain('No changes.');
    });

    it('keeps the KV cache inside the measured window and the context inside what that cache holds', async () => {
      const root = await edit();

      page().setKv(9);
      expect(page().draft()!.kvGb).toBe(4);
      page().setKv(1);
      fixture.detectChanges();

      expect(page().draft()).toEqual({ tp: 4, kvGb: 1, ctx: 5120 });
      expect(root.textContent).toContain('Up to about 5,120 tokens');
      expect(root.textContent).toContain('KV cache 4 → 1 GB per GPU');
      expect(root.textContent).toContain('Context 32768 → 5120');
      page().setCtx(999999);
      expect(page().draft()!.ctx).toBe(5120);
      page().setCtx(100);
      expect(page().draft()!.ctx).toBe(1024);
    });

    it('ignores input that is not a number and a TP that was not calibrated', async () => {
      await edit();

      page().setKv('abc');
      page().setCtx('abc');
      page().setTp(8);

      expect(page().draft()).toEqual({ tp: 4, kvGb: 4, ctx: 32768 });
    });

    it('saves the whole list with the revision it was read at and shows the result', async () => {
      const root = await edit();
      page().setKv(2);
      fixture.detectChanges();

      click(root, '.savebar .btn-primary');
      await settle();

      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, [
        {
          model_name: 'org/a',
          capability: { tensor_parallel_size: 4, kv_cache_memory_bytes: '2G', min_context_fraction: 1 },
          overrides: { max_model_len: 5120, quantization: 'awq' },
        },
      ]);
      expect(page().editing()).toBe(false);
      expect(root.textContent).toContain('Saved');
      expect(service['getNodeConfig']).toHaveBeenCalledTimes(2);
    });

    it('shows the checking state while the worker decides and locks the page', async () => {
      const root = await edit();
      page().setKv(2);
      fixture.detectChanges();
      let finish: (value: unknown) => void = () => undefined;
      service['replaceNodeConfig'].mockReturnValue(new Promise((resolve) => (finish = resolve)));

      click(root, '.savebar .btn-primary');
      fixture.detectChanges();

      expect(root.textContent).toContain('Checking the settings');
      expect(root.querySelector('.grid')!.hasAttribute('inert')).toBe(true);
      expect(root.querySelector<HTMLButtonElement>('.savebar .btn-secondary')!.disabled).toBe(true);
      page().cancelEdit();
      expect(page().editing()).toBe(true);

      finish({ provider_id: 4, config_revision: 4 });
      await settle();
      expect(page().editing()).toBe(false);
    });

    it('shows what the worker rejected, at the field and in the list, and keeps the input', async () => {
      const root = await edit();
      page().setCtx(8192);
      fixture.detectChanges();
      service['replaceNodeConfig'].mockRejectedValue({
        status: 400,
        error: {
          error: 'org/a: max_model_len: too long',
          errors: [{ model: 'org/a', key: 'max_model_len', message: 'too long', suggestion: null }],
        },
      });

      click(root, '.savebar .btn-primary');
      await settle();

      expect(root.textContent).toContain('Worker rejected the settings');
      expect(root.textContent).toContain('1 setting needs a change.');
      expect(root.querySelector('#ctx')!.getAttribute('aria-invalid')).toBe('true');
      expect(root.querySelector('.ferr')!.textContent).toContain('too long');
      expect(page().draft()!.ctx).toBe(8192);
      expect(page().editing()).toBe(true);
    });

    it('offers to reload after a conflict and leaves the editor with the newer list', async () => {
      const root = await edit();
      page().setKv(2);
      fixture.detectChanges();
      service['replaceNodeConfig'].mockRejectedValue({ status: 409, error: { error: 'Configuration changed meanwhile' } });

      click(root, '.savebar .btn-primary');
      await settle();
      expect(root.textContent).toContain('Configuration changed');

      click(root, '.banner .btn-secondary');
      await settle();

      expect(service['getNodeConfig']).toHaveBeenCalledTimes(2);
      expect(page().editing()).toBe(false);
      expect(page().failure()).toBeNull();
    });

    it('offers to try again when the worker cannot be reached', async () => {
      const root = await edit();
      page().setKv(2);
      fixture.detectChanges();
      service['replaceNodeConfig'].mockRejectedValueOnce({ status: 503, error: { error: 'Worker not connected' } });

      click(root, '.savebar .btn-primary');
      await settle();
      expect(root.textContent).toContain('Worker not reachable');

      click(root, '.banner .btn-danger');
      await settle();

      expect(service['replaceNodeConfig']).toHaveBeenCalledTimes(2);
      expect(page().editing()).toBe(false);
    });

    it('drops the draft on cancel', async () => {
      const root = await edit();
      page().setKv(2);

      click(root, '.savebar .btn-secondary');
      fixture.detectChanges();

      expect(page().editing()).toBe(false);
      expect(page().draft()).toBeNull();
      expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
    });

    it('offers no editing while the worker is offline', async () => {
      service['getNodeInsights'].mockResolvedValue(insights([insight()], false));
      const labels = Array.from((await create()).querySelectorAll('.head button')).map((b) => b.textContent!.trim());

      expect(labels).toEqual(['Share config']);
    });

    it('offers only the settings, not the placement, of a model that is not calibrated', async () => {
      service['getNodeInsights'].mockResolvedValue(
        insights([insight({ calibration: { status: 'not_calibrated', reason: null, results: [] } })]),
      );
      const root = await create();
      const labels = Array.from(root.querySelectorAll('.head button')).map((b) => b.textContent!.trim());

      expect(labels).toEqual(['Edit model settings', 'Share config', 'Calibrate model']);
      expect(root.textContent).not.toContain('Set placement');
    });

    it('starts a model without a placement from the best benchmark and calls it Configure', async () => {
      const best = { benchmark_id: 7, throughput: 52.3, settings: { kv_cache_memory_bytes: '2G', max_model_len: 5120 }, recorded_at: null };
      service['getNodeConfig'].mockResolvedValue({ ...config, entries: [] });
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            row: false,
            configured: false,
            benchmark: { best_eligible: best, best_observed: best, current: {}, eligible_for_comparison: true },
          }),
        ]),
      );
      const root = await create();
      expect(root.querySelector('.head button')!.textContent).toContain('Edit model settings');

      click(root, '.head button.btn-primary');
      fixture.detectChanges();

      expect(page().draft()).toEqual({ tp: 4, kvGb: 2, ctx: 5120 });
      expect(root.textContent).toContain('TP 4');
      // The values the editor starts with are not a choice of the admin.
      expect(page().dirty()).toBe(false);

      page().applyRecommendation();
      expect(page().placementPlan()).toBe('write');
      expect(page().dirty()).toBe(true);
    });

    it('takes the benchmark recommendation into the editor', async () => {
      const best = { benchmark_id: 7, throughput: 52.3, settings: { kv_cache_memory_bytes: '2G', max_model_len: 5120 }, recorded_at: null };
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            benchmark: { best_eligible: best, best_observed: best, current: { kv_cache_memory_bytes: '4G' }, eligible_for_comparison: true,
            },
          }),
        ]),
      );
      const root = await create();
      expect(root.querySelector('.banner--rec-view button')).toBeNull();

      click(root, '.head button.btn-primary');
      fixture.detectChanges();
      click(root, '.banner--rec button');
      fixture.detectChanges();

      expect(page().editing()).toBe(true);
      expect(page().draft()).toEqual({ tp: 4, kvGb: 2, ctx: 5120 });
    });

    it('shows the baseline and recorded selection metric, and links to all benchmarks', async () => {
      const best = {
        benchmark_id: 7,
        throughput: 52.3,
        settings: { kv_cache_memory_bytes: '2G', max_model_len: 5120 },
        recorded_at: null,
        baseline_throughput: 48.4,
      };
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            model_id: 9,
            benchmark: { best_eligible: best, best_observed: best, current: { kv_cache_memory_bytes: '4G' }, eligible_for_comparison: true,
            },
          }),
        ]),
      );
      const root = await create();

      expect(root.querySelector('.banner--rec-view')!.textContent).toContain('Recommendation not in use');
      expect(root.querySelector('.banner--rec-view')!.textContent).toContain('48.4 → 52.3 tok/s, benchmark #7.');
      expect(Array.from(root.querySelectorAll('.bm-link'), link => link.getAttribute('href'))).toEqual([
        '/models/9/details?tab=performance&worker=4&benchmark=7',
        '/models/9/details?tab=performance&worker=4',
      ]);
    });

    it('shows response-time recommendations when throughput is unavailable', async () => {
      const best = { benchmark_id: 8, throughput: null, baseline_median_latency_ms: 900, median_latency_ms: 800,
        selection_policy: 'end_to_end_latency_v1', settings: { kv_cache_memory_bytes: '2G' }, recorded_at: null,
      };
      service['getNodeInsights'].mockResolvedValue(insights([insight({
        benchmark: { best_eligible: best, best_observed: best, current: { kv_cache_memory_bytes: '4G' }, eligible_for_comparison: true,
            },
      }),
        ]),
      );
      const root = await create();
      expect(root.querySelector('.banner--rec-view')!.textContent).toContain('900 ms → 800 ms median, benchmark #8');
    });

    it('names the throughput when no run was compared, and leaves out the link for a model outside the catalog', async () => {
      const best = { benchmark_id: 7, throughput: 52.3, settings: { kv_cache_memory_bytes: '2G' }, recorded_at: null };
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            benchmark: { best_eligible: best, best_observed: best, current: { kv_cache_memory_bytes: '4G' }, eligible_for_comparison: true,
            },
          }),
        ]),
      );
      const root = await create();

      expect(root.querySelector('.banner--rec-view')!.textContent).toContain('52.3 tok/s, benchmark #7.');
      expect(root.querySelector('.bm-link')).toBeNull();
    });
  });

  describe('after a save', () => {
    const page = (): NodeModel => fixture.componentInstance;
    const reads = (): number => service['getNodeInsights'].mock.calls.length;
    /** Fake timers come after the page is built, which waits for a real one. */
    const fake = (): void => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    };
    const advance = async (ms: number): Promise<void> => {
      await vi.advanceTimersByTimeAsync(ms);
      fixture.detectChanges();
    };
    const saved = async (): Promise<void> => {
      await create();
      fake();
      page().startEdit();
      page().setAdv('max_num_seqs', '8');
      await page().save();
      await advance(0);
    };

    afterEach(() => vi.useRealTimers());

    it('reads the status again while the worker reports its new calibration keys', async () => {
      await saved();
      const before = reads();

      await advance(SETTLE_REREAD_MS[0]);
      expect(reads()).toBe(before + 1);

      await advance(SETTLE_REREAD_MS[1] - SETTLE_REREAD_MS[0]);
      expect(reads()).toBe(before + 2);

      await advance(60000);
      expect(reads()).toBe(before + 2);
    });

    it('leaves the page alone while the admin edits again', async () => {
      await saved();
      const before = reads();
      page().startEdit();

      await advance(SETTLE_REREAD_MS[1]);

      expect(reads()).toBe(before);
    });

    it('does not read for another model once the page changed', async () => {
      await saved();
      query.next(convertToParamMap({ model: 'org/other' }));
      await advance(0);
      const afterChange = reads();

      await advance(SETTLE_REREAD_MS[1]);

      expect(reads()).toBe(afterChange);
    });

    it('does not read again without a save', async () => {
      await create();
      fake();
      const before = reads();

      await advance(SETTLE_REREAD_MS[1] * 2);

      expect(reads()).toBe(before);
    });
  });

  describe('while a calibration runs', () => {
    const page = (): NodeModel => fixture.componentInstance;
    const running = () => insights([insight({ calibrating: true })]);

    beforeEach(() => vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] }));
    afterEach(() => vi.useRealTimers());

    it('reads the state again until the calibration is done, then stops', async () => {
      service['getNodeInsights'].mockResolvedValue(running());
      await create();
      const before = service['getNodeInsights'].mock.calls.length;
      expect(page().calibrating()).toBe(true);

      service['getNodeInsights'].mockResolvedValue(insights([insight({ calibrating: false })]));
      vi.advanceTimersByTime(CALIBRATION_POLL_MS);
      await settle();

      expect(service['getNodeInsights'].mock.calls.length).toBe(before + 1);
      expect(page().calibrating()).toBe(false);

      vi.advanceTimersByTime(CALIBRATION_POLL_MS * 4);
      await settle();
      expect(service['getNodeInsights'].mock.calls.length).toBe(before + 1);
    });

    it('does not read it again when nothing is calibrating', async () => {
      await create();
      const before = service['getNodeInsights'].mock.calls.length;

      vi.advanceTimersByTime(CALIBRATION_POLL_MS * 4);
      await settle();

      expect(service['getNodeInsights'].mock.calls.length).toBe(before);
    });

    /** The editor is locked while a calibration runs, so it is open only when the run began after it opened. */
    const openEditorAsStartedBeforeTheRun = (): void => {
      page().editing.set(true);
      page().draft.set(page()['initialPlacement']());
      page()['editRevision'] = page().config()?.revision ?? null;
      page()['loadToken']++;
    };

    it('leaves the configuration alone while the admin edits it', async () => {
      service['getNodeInsights'].mockResolvedValue(running());
      await create();
      openEditorAsStartedBeforeTheRun();
      const before = service['getNodeConfig'].mock.calls.length;

      vi.advanceTimersByTime(CALIBRATION_POLL_MS * 2);
      await settle();

      expect(service['getNodeConfig'].mock.calls.length).toBe(before);
    });

    it('does not let a read still on its way replace the configuration under an open editor', async () => {
      service['getNodeInsights'].mockResolvedValue(running());
      await create();
      let late: (value: unknown) => void = () => undefined;
      service['getNodeConfig'].mockReturnValueOnce(new Promise((resolve) => (late = resolve)));

      vi.advanceTimersByTime(CALIBRATION_POLL_MS);
      openEditorAsStartedBeforeTheRun();
      // Another admin saved meanwhile: the answer of the read already carries the newer revision.
      late({ ...config, revision: 9 });
      await settle();

      expect(page().config()?.revision).toBe(3);
      await page().save();
      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, expect.anything());
    });

    it('stops when the page is closed', async () => {
      service['getNodeInsights'].mockResolvedValue(running());
      await create();
      const before = service['getNodeInsights'].mock.calls.length;

      fixture.destroy();
      vi.advanceTimersByTime(CALIBRATION_POLL_MS * 4);

      expect(service['getNodeInsights'].mock.calls.length).toBe(before);
    });
  });

  describe('answers that arrive late', () => {
    const page = (): NodeModel => fixture.componentInstance;

    it('keeps the newer data when an older request answers last', async () => {
      await create();
      let slow: (value: unknown) => void = () => undefined;
      service['getNodeConfig'].mockReturnValueOnce(new Promise((resolve) => (slow = resolve)));
      const first = page().load();
      service['getNodeConfig'].mockResolvedValueOnce({ ...config, revision: 9 });
      await page().load();

      slow({ ...config, revision: 5 });
      await first;

      expect(page().config()?.revision).toBe(9);
      expect(page().loading()).toBe(false);
    });

    it('does not show the result of a save on the model opened meanwhile', async () => {
      await create();
      page().startEdit();
      let finish: (value: unknown) => void = () => undefined;
      service['replaceNodeConfig'].mockReturnValue(new Promise((resolve) => (finish = resolve)));

      const saving = page().save();
      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();
      finish({ provider_id: 4, config_revision: 4 });
      await saving;
      await settle();

      expect(page().notice()).toBeNull();
      expect(page().saving()).toBe(false);
    });

    it('does not show the failure of a save on the model opened meanwhile', async () => {
      await create();
      page().startEdit();
      let fail: (reason: unknown) => void = () => undefined;
      service['replaceNodeConfig'].mockReturnValue(new Promise((_, reject) => (fail = reject)));

      const saving = page().save();
      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();
      fail({ status: 409, error: { error: 'Configuration changed meanwhile' } });
      await saving;

      expect(page().failure()).toBeNull();
    });

    it('does not say a calibration started on the model opened meanwhile', async () => {
      await create();
      page().modelName.set('org/a');
      let finish: (value: unknown) => void = () => undefined;
      service['calibrateModel'].mockReturnValue(new Promise((resolve) => (finish = resolve)));
      service['getNodeInsights'].mockResolvedValue(
        insights([insight({ calibration: { status: 'not_calibrated', reason: null, results: [] } })]),
      );
      await page().load();

      const starting = page().calibrate();
      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();
      finish({ count: 1, message: 'started' });
      await starting;

      expect(page().notice()).toBeNull();
    });
  });

  describe('placement that stays automatic', () => {
    const page = (): NodeModel => fixture.componentInstance;
    const unplaced = (): void => {
      service['getNodeConfig'].mockResolvedValue({
        ...config,
        entries: [
          {
            model_name: 'org/a',
            capability: {},
            overrides: { quantization: 'awq' },
          },
        ],
      });
      service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false })]));
    };
    const startEditing = async (): Promise<void> => {
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
    };

    it('stores another setting without turning TP, KV cache and context into a choice', async () => {
      unplaced();
      await startEditing();

      page().setAdv('max_num_seqs', '8');
      await page().save();

      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, [
        {
          model_name: 'org/a',
          capability: {},
          overrides: { quantization: 'awq', max_num_seqs: 8 },
        },
      ]);
    });

    it('does not count the default placement as a change, however it is reached', async () => {
      unplaced();
      await startEditing();

      page().setKv(2);
      expect(page().placementPlan()).toBe('write');
      page().setKv(4);
      page().setCtx(32768);

      expect(page().draft()).toEqual(page().defaultPlacement());
      expect(page().placementPlan()).toBe('none');
      expect(page().dirty()).toBe(false);
    });

    it('stores a placement the admin moved away from the default', async () => {
      unplaced();
      await startEditing();

      page().setKv(2);
      await page().save();

      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, [
        {
          model_name: 'org/a',
          capability: { tensor_parallel_size: 4, kv_cache_memory_bytes: '2G' },
          overrides: { quantization: 'awq', max_model_len: 5120 },
        },
      ]);
    });

    it('turns a stored placement back to automatic when it returns to the default', async () => {
      service['getNodeConfig'].mockResolvedValue({
        ...config,
        entries: [
          {
            model_name: 'org/a',
            capability: {
              tensor_parallel_size: 4,
              kv_cache_memory_bytes: '2G',
              min_context_fraction: 1,
            },
            overrides: { max_model_len: 5120, quantization: 'awq' },
          },
        ],
      });
      await startEditing();
      expect(page().draft()).toEqual({ tp: 4, kvGb: 2, ctx: 5120 });

      page().setKv(4);
      page().setCtx(32768);
      expect(page().placementPlan()).toBe('clear');
      expect(page().changes()).toContain('Placement: automatic');
      await page().save();

      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, [
        {
          model_name: 'org/a',
          capability: { min_context_fraction: 1 },
          overrides: { quantization: 'awq' },
        },
      ]);
    });

    it('turns a partly stored placement back to automatic at the default', async () => {
      service['getNodeConfig'].mockResolvedValue({
        ...config,
        entries: [
          {
            model_name: 'org/a',
            capability: {},
            overrides: { max_model_len: 4096, quantization: 'awq' },
          },
        ],
      });
      service['getNodeInsights'].mockResolvedValue(insights([insight({ configured: false })]));
      await startEditing();

      page().setCtx(32768);
      expect(page().draft()).toEqual(page().defaultPlacement());
      expect(page().placementPlan()).toBe('clear');
      await page().save();

      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, [
        {
          model_name: 'org/a',
          capability: {},
          overrides: { quantization: 'awq' },
        },
      ]);
    });

    it('keeps a stored placement while only another setting changes', async () => {
      await startEditing();

      page().setAdv('quantization', 'gptq');
      expect(page().placementPlan()).toBe('none');
      await page().save();

      expect(service['replaceNodeConfig']).toHaveBeenCalledWith(4, 3, [
        {
          model_name: 'org/a',
          capability: {
            tensor_parallel_size: 4,
            kv_cache_memory_bytes: '4G',
            min_context_fraction: 1,
          },
          overrides: { max_model_len: 32768, quantization: 'gptq' },
        },
      ]);
    });

    it('forgets what was moved when the editor is closed and opened again', async () => {
      unplaced();
      await startEditing();
      page().setKv(2);
      page().cancelEdit();

      page().startEdit();

      expect(page().placementPlan()).toBe('none');
      expect(page().dirty()).toBe(false);
    });
  });

  describe('editing the advanced settings', () => {
    const page = (): NodeModel => fixture.componentInstance;
    const start = async (): Promise<HTMLElement> => {
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      return root;
    };

    it('shows the fields of the entry and counts a change of one of them', async () => {
      const root = await start();
      page().allOpen.set(true);
      fixture.detectChanges();

      expect(root.querySelector<HTMLInputElement>('#adv-quantization')!.value).toBe('awq');
      expect(root.querySelector<HTMLInputElement>('#adv-min_context_fraction')!.value).toBe('100');
      expect(page().dirty()).toBe(false);

      page().setAdv('quantization', 'gptq');
      fixture.detectChanges();

      expect(page().dirty()).toBe(true);
      expect(root.textContent).toContain('Quantization: awq → gptq');
    });

    it('blocks Save with a message at the field while a value cannot be right', async () => {
      const root = await start();

      page().setAdv('max_num_seqs', '0');
      fixture.detectChanges();

      expect(root.querySelector('#adv-max_num_seqs')!.getAttribute('aria-invalid')).toBe('true');
      expect(root.textContent).toContain('whole number');
      expect(root.querySelector<HTMLButtonElement>('.savebar .btn-primary')!.disabled).toBe(true);
    });

    it('saves the changed setting with the rest of the entry', async () => {
      const root = await start();
      page().setAdv('max_num_seqs', '16');
      page().addCustom();
      page().setCustom(0, 'key', 'depth');
      page().setCustom(0, 'value', '3');
      fixture.detectChanges();

      root.querySelector<HTMLButtonElement>('.savebar .btn-primary')!.click();
      await settle();

      const [, , entries] = service['replaceNodeConfig'].mock.calls[0];
      expect(entries[0].overrides).toMatchObject({ max_model_len: 32768, max_num_seqs: 16, quantization: 'awq', depth: 3 });
      expect(entries[0].capability.min_context_fraction).toBe(1);
    });

    it('adds and removes custom settings', async () => {
      await start();

      page().addCustom();
      page().addCustom();
      page().removeCustom(0);

      expect(page().adv()!.custom).toHaveLength(1);
    });

    it('shows the worker refusal at a custom setting and applies its suggestion', async () => {
      const root = await start();
      page().addCustom();
      page().setCustom(0, 'key', 'max_modell_len');
      page().setCustom(0, 'value', '8192');
      fixture.detectChanges();
      service['replaceNodeConfig'].mockRejectedValue({
        status: 400,
        error: {
          error: 'org/a: max_modell_len: unknown setting (did you mean max_model_len?)',
          errors: [{ model: 'org/a', key: 'max_modell_len', message: 'unknown setting', suggestion: 'max_model_len' }],
        },
      });

      root.querySelector<HTMLButtonElement>('.savebar .btn-primary')!.click();
      await settle();

      expect(root.textContent).toContain('unknown setting');
      const fix = root.querySelector<HTMLButtonElement>('.fix')!;
      expect(fix.textContent).toContain('max_model_len');
      fix.click();
      fixture.detectChanges();

      expect(page().adv()!.custom[0].key).toBe('max_model_len');
    });

    it('drops the settings draft on cancel and after a save', async () => {
      const root = await start();
      page().setAdv('quantization', 'gptq');

      root.querySelector<HTMLButtonElement>('.savebar .btn-secondary')!.click();
      fixture.detectChanges();
      expect(page().adv()).toBeNull();

      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      expect(page().adv()!.values['quantization']).toBe('awq');
    });
  });

  describe('calibrating the model', () => {
    const uncalibrated = (extra: Partial<NodeModelInsight> = {}) =>
      insights([
        insight({
          row: false,
          configured: false,
          calibration: { status: 'not_calibrated', reason: null, results: [] },
          ...extra,
        }),
      ]);
    const button = (root: HTMLElement): HTMLButtonElement | undefined =>
      Array.from(root.querySelectorAll('button')).find((b) => b.textContent?.includes('Calibrat')) as HTMLButtonElement
        | undefined;

    it('offers the calibration for a model that has none and starts it', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated());
      const root = await create();

      expect(root.textContent).toContain('Calibration settings');
      expect(button(root)!.textContent).toContain('Calibrate model');
      // The button only asks; the calibration starts when the admin confirms.
      button(root)!.click();
      fixture.detectChanges();
      expect(fixture.componentInstance.calibrateAsk()).toBe(true);
      expect(service['calibrateModel']).not.toHaveBeenCalled();

      await fixture.componentInstance.calibrate();
      await settle();

      expect(fixture.componentInstance.calibrateAsk()).toBe(false);
      expect(service['calibrateModel']).toHaveBeenCalledWith(4, 'org/a');
      expect(root.textContent).toContain('Calibration started');
    });

    it('stops a running calibration after the admin confirms', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated({ calibrating: true }));
      const root = await create();
      const stop = (): HTMLButtonElement | undefined =>
        Array.from(root.querySelectorAll('button')).find((b) => b.textContent?.includes('Stop calibration')) as
          HTMLButtonElement
          | undefined;

      expect(stop()).toBeDefined();
      stop()!.click();
      fixture.detectChanges();
      expect(fixture.componentInstance.stopAsk()).toBe(true);
      expect(service['stopCalibration']).not.toHaveBeenCalled();

      await fixture.componentInstance.stopCalibration();
      await settle();

      expect(fixture.componentInstance.stopAsk()).toBe(false);
      expect(service['stopCalibration']).toHaveBeenCalledWith(4);
      expect(root.textContent).toContain('Calibration stopped');
    });

    it('says that the stop failed, not that the start did', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated({ calibrating: true }));
      service['stopCalibration'].mockRejectedValue({ status: 409, error: { error: 'Worker commands are disabled' } });
      const root = await create();

      await fixture.componentInstance.stopCalibration();
      await settle();

      const banner = root.querySelector('.banner--err')!.textContent!;
      expect(banner).toContain('Calibration not stopped');
      expect(banner).toContain('Worker commands are disabled');
      expect(banner).not.toContain('not started');
    });

    it('says how a calibration ended and drops the notice of its start', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated());
      const root = await create();
      await fixture.componentInstance.calibrate();
      await settle();
      expect(root.textContent).toContain('Calibration started');

      // The node reports the calibration: the notice of the start gives way to the banner.
      fixture.componentInstance.insights.set(uncalibrated({ calibrating: true }));
      fixture.detectChanges();
      expect(root.textContent).not.toContain('Calibration started');
      expect(root.textContent).toContain('The worker is measuring this model.');

      // It ends with a result.
      fixture.componentInstance.insights.set(insights([insight({ calibrating: false })]));
      fixture.detectChanges();
      expect(root.textContent).not.toContain('The worker is measuring this model.');
      expect(root.textContent).toContain('Calibration finished');
    });

    it('says so when a calibration ended without a result', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated({ calibrating: true }));
      const root = await create();

      fixture.componentInstance.insights.set(uncalibrated());
      fixture.detectChanges();

      expect(root.textContent).toContain('Calibration ended without a result');
    });

    it('offers no stop while nothing is calibrating', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated());
      const root = await create();

      expect(root.textContent).not.toContain('Stop calibration');
    });

    it('says why a model cannot be calibrated instead of calling it not calibrated yet', async () => {
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            row: false,
            configured: false,
            calibration: { status: 'unsupported', reason: 'Needs more memory than the node has.', results: [] },
          }),
        ]),
      );
      const root = await create();

      expect(root.textContent).toContain('Calibration not supported');
      expect(root.textContent).toContain('Needs more memory than the node has.');
      expect(root.textContent).not.toContain('Not calibrated yet');
      expect(button(root)).toBeUndefined();
      expect(root.textContent).not.toContain('when it calibrates this model');
    });

    it('links an unsupported model to the error report of its calibration', async () => {
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            row: false,
            configured: false,
            model_id: 9,
            calibration: { status: 'unsupported', reason: 'Needs more memory than the node has.', results: [] },
          }),
        ]),
      );
      const root = await create();

      const link = root.querySelector<HTMLAnchorElement>('.banner--err a.banner-action')!;
      expect(link.textContent).toContain('Open the error report');
      expect(link.getAttribute('href')).toBe('/models/9/details?tab=error_report');
    });

    describe('retrying an unsupported model', () => {
      const unsupported = (extra: Partial<NodeModelInsight> = {}) =>
        insights([
          insight({
            row: false,
            configured: false,
            model_id: 9,
            calibration: { status: 'unsupported', reason: 'unsupported-architecture: Qwen4ForCausalLM', results: [] },
            ...extra,
          }),
        ]);
      const retry = (root: HTMLElement): HTMLButtonElement | undefined =>
        Array.from(root.querySelectorAll<HTMLButtonElement>('.banner--err button')).find((b) =>
          b.textContent?.includes('Retry calibration'),
        );

      beforeEach(() => {
        service['retryCalibration'] = vi.fn().mockResolvedValue({ message: 'started', count: 1, models: ['org/a'] });
      });

      it('offers the retry next to the error report only for an unsupported model', async () => {
        service['getNodeInsights'].mockResolvedValue(unsupported());
        let root = await create();
        expect(retry(root)).toBeDefined();
        expect(retry(root)!.disabled).toBe(false);
        expect(retry(root)!.parentElement!.querySelector('a.banner-action')?.textContent).toContain('Open the error report');

        TestBed.resetTestingModule();
        service['getNodeInsights'].mockResolvedValue(
          insights([insight({ calibration: { status: 'not_calibrated', reason: null, results: [] } })]),
        );
        root = await create();
        expect(root.textContent).not.toContain('Retry calibration');

        TestBed.resetTestingModule();
        service['getNodeInsights'].mockResolvedValue(insights([insight()]));
        root = await create();
        expect(root.textContent).not.toContain('Retry calibration');
      });

      it('is switched off while the worker is offline', async () => {
        service['getNodeInsights'].mockResolvedValue({ ...unsupported(), worker: { online: false, calibrating: false, supports_actions: {}, config_revision: 3 },
        });
        const root = await create();

        expect(retry(root)!.disabled).toBe(true);
        expect(retry(root)!.getAttribute('title')).toContain('must be online');
      });

      it('asks first, then retries in one request and shows the calibration', async () => {
        service['getNodeInsights'].mockResolvedValue(unsupported());
        const root = await create();

        retry(root)!.click();
        fixture.detectChanges();
        expect(fixture.componentInstance.retryAsk()).toBe(true);
        expect(service['retryCalibration']).not.toHaveBeenCalled();

        service['getNodeInsights'].mockResolvedValue(
          unsupported({ calibrating: true, calibration: { status: 'not_calibrated', reason: null, results: [] } }),
        );
        const reads = service['getNodeInsights'].mock.calls.length;
        await fixture.componentInstance.retryCalibration();
        await settle();

        expect(fixture.componentInstance.retryAsk()).toBe(false);
        expect(service['retryCalibration']).toHaveBeenCalledWith(4, 'org/a');
        expect(service['calibrateModel']).not.toHaveBeenCalled();
        expect(service['getNodeInsights'].mock.calls.length).toBeGreaterThan(reads);
        expect(root.textContent).not.toContain('Calibration not supported');
        expect(root.textContent).toContain('The worker is measuring this model.');
      });

      it('shows the busy state and does not send twice while the request runs', async () => {
        service['getNodeInsights'].mockResolvedValue(unsupported());
        const root = await create();
        let finish: (value: unknown) => void = () => undefined;
        service['retryCalibration'].mockReturnValue(new Promise((resolve) => (finish = resolve)));

        void fixture.componentInstance.retryCalibration();
        void fixture.componentInstance.retryCalibration();
        await new Promise((resolve) => setTimeout(resolve, 0));
        fixture.detectChanges();

        expect(service['retryCalibration']).toHaveBeenCalledTimes(1);
        expect(retry(root)!.disabled).toBe(true);
        expect(retry(root)!.getAttribute('aria-busy')).toBe('true');
        expect(retry(root)!.querySelector('.pi-spinner')).not.toBeNull();
        finish({ count: 1 });
        await settle();
      });

      it('shows the message when the worker started nothing', async () => {
        service['getNodeInsights'].mockResolvedValue(unsupported());
        const root = await create();
        service['retryCalibration'].mockResolvedValue({ count: 0, message: 'The worker is busy with another calibration.', models: [] });

        await fixture.componentInstance.retryCalibration();
        await settle();

        const banner = root.querySelector('[role="alert"].banner--err')!.textContent!;
        expect(banner).toContain('Calibration not started');
        expect(banner).toContain('The worker is busy with another calibration.');
        expect(root.textContent).not.toContain('Calibration started');
      });

      it('shows the error of a refused retry and reads the state again', async () => {
        service['getNodeInsights'].mockResolvedValue(unsupported());
        const root = await create();
        service['retryCalibration'].mockRejectedValue({ status: 404, error: { error: 'org/a is not marked unsupported on provider 4' } });
        const reads = service['getNodeInsights'].mock.calls.length;

        await fixture.componentInstance.retryCalibration();
        await settle();

        const banner = root.querySelector('[role="alert"].banner--err')!.textContent!;
        expect(banner).toContain('Calibration not started');
        expect(banner).toContain('org/a is not marked unsupported on provider 4');
        expect(service['calibrateModel']).not.toHaveBeenCalled();
        expect(service['getNodeInsights'].mock.calls.length).toBeGreaterThan(reads);
        expect(retry(root)!.disabled).toBe(false);
      });

      it('names the retry when the request fails without a message', async () => {
        service['getNodeInsights'].mockResolvedValue(unsupported());
        const root = await create();
        service['retryCalibration'].mockRejectedValue({ status: 500 });

        await fixture.componentInstance.retryCalibration();
        await settle();

        expect(root.querySelector('[role="alert"].banner--err')!.textContent).toContain('The calibration could not be retried.');
      });
    });

    it('offers it again for an outdated calibration and says why', async () => {
      service['getNodeInsights'].mockResolvedValue(
        insights([insight({ calibration: { status: 'outdated', reason: null, results: [] } })]));
      const root = await create();

      expect(root.textContent).toContain('no longer matches');
      expect(button(root)).toBeDefined();
    });

    it('offers nothing for a calibrated model', async () => {
      const root = await create();

      expect(root.textContent).not.toContain('Calibration settings');
    });

    it('is switched off while the worker is offline or already measuring the model', async () => {
      service['getNodeInsights'].mockResolvedValue({ ...uncalibrated(), worker: { online: false, calibrating: false, supports_actions: {}, config_revision: 3 },
      });
      let root = await create();
      expect(button(root)!.disabled).toBe(true);
      expect(button(root)!.getAttribute('title')).toContain('must be online');

      TestBed.resetTestingModule();
      service['getNodeInsights'].mockResolvedValue(uncalibrated({ calibrating: true }));
      root = await create();
      expect(button(root)!.textContent).toContain('Calibrating');
      expect(button(root)!.disabled).toBe(true);
    });

    it('says so when the worker has nothing to calibrate or refuses', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated());
      const root = await create();
      service['calibrateModel'].mockResolvedValue({ count: 0, message: 'org/a does not need calibration' });

      await fixture.componentInstance.calibrate();
      await settle();
      expect(root.textContent).toContain('org/a does not need calibration');

      service['calibrateModel'].mockRejectedValue({ status: 409, error: { error: 'Worker is reserved for nightly benchmarks' } });
      await fixture.componentInstance.calibrate();
      await settle();
      expect(root.textContent).toContain('Worker is reserved for nightly benchmarks');
    });

    it('does not start twice while the request runs', async () => {
      service['getNodeInsights'].mockResolvedValue(uncalibrated());
      const root = await create();
      let finish: (value: unknown) => void = () => undefined;
      service['calibrateModel'].mockReturnValue(new Promise((resolve) => (finish = resolve)));

      void fixture.componentInstance.calibrate();
      void fixture.componentInstance.calibrate();
      await new Promise((resolve) => setTimeout(resolve, 0));

      expect(service['calibrateModel']).toHaveBeenCalledTimes(1);
      finish({ count: 1 });
      await settle();
    });
  });

  describe('approving custom model code', () => {
    const COMMIT = 'a'.repeat(40);
    const hub = (answer: unknown) =>
      vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: answer !== null, json: async () => answer }));
    beforeEach(() => hub({ sha: COMMIT }));
    afterEach(() => vi.unstubAllGlobals());

    const waiting = () =>
      insights([
        insight({
          row: false,
          configured: false,
          model_id: 9,
          calibration: { status: 'unsupported', reason: 'requires-trust-remote-code', results: [] },
        }),
      ]);
    const approval = (root: HTMLElement) => root.querySelector<HTMLInputElement>('.approval input[role="switch"]');

    describe('reviewing existing custom code settings', () => {
      const savedConfig = (args = ['--trust-remote-code']): NodeConfig => ({
        ...config,
        entries: [
          {
            ...config.entries[0],
            overrides: { ...config.entries[0].overrides, gpu_memory_utilization: 0.875, extra_args: ['--dtype', 'auto', ...args] },
          },
          { model_name: 'org/b', capability: {}, overrides: { extra_args: ['--enforce-eager'] } },
        ],
      });
      const approve = (root: HTMLElement) =>
        [...root.querySelectorAll('button')].find((button) => button.textContent?.trim() === 'Approve and save');
      const review = (root: HTMLElement) =>
        [...root.querySelectorAll('a')].find((link) => link.textContent?.trim() === 'Review code');
      const openCode = (root: HTMLElement) => {
        review(root)!.click();
        fixture.detectChanges();
      };
      const pinnedArgs = (commit: string) => [`--revision=${commit}`, `--code-revision=${commit}`, '--trust-remote-code'];

      beforeEach(() => {
        service['getNodeConfig'].mockResolvedValue(savedConfig());
        service['getRemoteCodeRejection'] = vi.fn().mockResolvedValue({ commit: null });
      });

      it('opens the exact source tree for a calibrated model and saves only the reviewed arguments on approval', async () => {
        const root = await create();
        await settle();
        expect(root.textContent).toContain('Review custom model code');
        expect(review(root)?.href).toBe(`https://huggingface.co/org/a/tree/${COMMIT}`);
        expect(approve(root)!.disabled).toBe(true);
        openCode(root);
        expect(approve(root)!.disabled).toBe(false);
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();

        const expected = savedConfig(pinnedArgs(COMMIT));
        service['getNodeConfig'].mockResolvedValue({ ...expected, revision: 4 });
        approve(root)!.click();
        await settle();

        expect(service['replaceNodeConfig']).toHaveBeenCalledExactlyOnceWith(4, 3, expected.entries);
        expect(fixture.componentInstance.editing()).toBe(false);
        expect(root.textContent).not.toContain('Review custom model code');
      });

      it.each([
        ['missing', ['--trust_remote_code', '--revision', 'b'.repeat(40)]],
        ['mismatched', ['--trust-remote-code', '--revision=' + 'b'.repeat(40), '--code_revision=' + 'c'.repeat(40)]],
      ] as const)('reviews the existing model revision when the code revision is %s', async (_, args) => {
        const revision = 'b'.repeat(40);
        service['getNodeConfig'].mockResolvedValue(savedConfig([...args]));
        const root = await create();
        await settle();

        expect(review(root)?.href).toBe(`https://huggingface.co/org/a/tree/${revision}`);
        openCode(root);
        approve(root)!.click();
        await settle();
        expect(service['replaceNodeConfig']).toHaveBeenCalledExactlyOnceWith(4, 3, savedConfig(pinnedArgs(revision)).entries);
      });

      it('keeps the opened revision across polls and requires another review if the saved revision changes', async () => {
        const root = await create();
        await settle();
        openCode(root);
        const other = 'd'.repeat(40);
        hub({ sha: other });
        const page = fixture.componentInstance;
        page.config.set(savedConfig());
        await settle();
        expect(fetch).not.toHaveBeenCalled();
        expect(approve(root)!.disabled).toBe(false);
        page.config.set(savedConfig(['--trust-remote-code', '--revision=' + other]));
        await settle();
        expect(review(root)?.href).toBe(`https://huggingface.co/org/a/tree/${other}`);
        expect(approve(root)!.disabled).toBe(true);
        await page.approveAndSave(other);
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
      });

      it('requires a full reviewed commit if the Hub cannot supply one', async () => {
        hub(null);
        const root = await create();
        await settle();
        const field = root.querySelector<HTMLInputElement>('input[aria-label="Commit hash to approve"]')!;
        const type = (value: string) => {
          field.value = value;
          field.dispatchEvent(new Event('input'));
          fixture.detectChanges();
        };
        type('abc123');
        expect(approve(root)!.disabled).toBe(true);
        expect(review(root)).toBeUndefined();
        type(COMMIT);
        expect(review(root)?.href).toBe(`https://huggingface.co/org/a/tree/${COMMIT}`);
        openCode(root);
        type('c'.repeat(40));
        expect(approve(root)!.disabled).toBe(true);
        await fixture.componentInstance.approveAndSave(COMMIT);
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
        type(COMMIT);
        approve(root)!.click();
        await settle();
        expect(service['replaceNodeConfig']).toHaveBeenCalledExactlyOnceWith(4, 3, savedConfig(pinnedArgs(COMMIT)).entries);
      });

      it.each(['offline', 'calibrating', 'editing'])('prevents a direct approval while %s', async (state) => {
        service['getNodeInsights'].mockResolvedValue(insights([insight({ calibrating: state === 'calibrating' })], state !== 'offline'));
        const root = await create();
        await settle();
        openCode(root);
        if (state === 'editing') {
          fixture.componentInstance.startEdit();
          fixture.componentInstance.setAdv('max_num_seqs', '24');
          fixture.detectChanges();
          expect(approve(root)).toBeUndefined();
        } else {
          expect(approve(root)?.disabled).toBe(true);
          approve(root)!.click();
        }
        await fixture.componentInstance.approveAndSave(COMMIT);
        expect(service['replaceNodeConfig']).not.toHaveBeenCalled();
      });

      it('shows a configuration conflict without retrying approval on a newer revision', async () => {
        service['replaceNodeConfig'].mockRejectedValue({ status: 409, error: { error: 'Configuration changed meanwhile' } });
        const root = await create();
        await settle();
        openCode(root);
        approve(root)!.click();
        await settle();
        expect(root.textContent).toContain('Configuration changed');
        expect(service['replaceNodeConfig']).toHaveBeenCalledTimes(1);
      });
    });

    it('asks for the approval instead of offering a retry', async () => {
      service['getNodeInsights'].mockResolvedValue(waiting());
      const root = await create();

      expect(root.textContent).toContain('Custom model code needs your approval');
      expect(approval(root)!.checked).toBe(false);
      expect(root.textContent).not.toContain('Retry calibration');
    });

    it('does not show the approval for another reason', async () => {
      service['getNodeInsights'].mockResolvedValue(
        insights([
          insight({
            row: false,
            configured: false,
            calibration: { status: 'unsupported', reason: 'unsupported-architecture', results: [] },
          }),
        ]),
      );

      expect(approval(await create())).toBeNull();
    });

    it('shows the commit it found on the Hub and links to the page of that commit', async () => {
      service['getNodeInsights'].mockResolvedValue(waiting());
      const root = await create();
      await settle();

      expect(globalThis.fetch).toHaveBeenCalledWith('https://huggingface.co/api/models/org/a', expect.anything());
      const link = root.querySelector<HTMLAnchorElement>('.banner--approval a');
      expect(link!.href).toBe(`https://huggingface.co/org/a/commit/${COMMIT}`);
      expect(root.textContent).toContain(COMMIT);
    });

    it('pins the reviewed commit next to the flag in the arguments of this model only, and takes the flag out again', async () => {
      service['getNodeInsights'].mockResolvedValue(waiting());
      const root = await create();
      await settle();
      const page = fixture.componentInstance;

      approval(root)!.click();
      fixture.detectChanges();

      expect(page.editing()).toBe(true);
      const lines = page.adv()!.values['extra_args'].split('\n');
      expect(lines).toEqual(expect.arrayContaining(['--trust-remote-code', `--revision=${COMMIT}`, `--code-revision=${COMMIT}`]));
      expect(page.remoteCodeAllowed()).toBe(true);

      page.setRemoteCode(false);
      expect(page.adv()!.values['extra_args'].split('\n')).not.toContain('--trust-remote-code');
      expect(page.remoteCodeAllowed()).toBe(false);
    });

    it('cannot be switched on before there is a full commit hash', async () => {
      hub(null);
      service['getNodeInsights'].mockResolvedValue(waiting());
      const root = await create();
      await settle();
      const page = fixture.componentInstance;

      expect(approval(root)!.disabled).toBe(true);
      page.setRemoteCode(true);
      expect(page.remoteCodeAllowed()).toBe(false);

      page.commitInput.set('abc123');
      expect(page.canAllowRemoteCode()).toBe(false);
      page.commitInput.set(COMMIT.toUpperCase());
      expect(page.canAllowRemoteCode()).toBe(true);
    });

    it('does not carry a typed commit over to another model', async () => {
      const OTHER = 'b'.repeat(40);
      service['getNodeInsights'].mockImplementation(async () =>
        insights(
          ['org/a', 'org/b'].map((name) =>
            insight({
              model_name: name,
              row: false,
              configured: false,
              model_id: 9,
              calibration: { status: 'unsupported', reason: 'requires-trust-remote-code', results: [] },
            }),
          ),
        ),
      );
      hub(null);
      await create();
      await settle();
      const page = fixture.componentInstance;
      page.commitInput.set(COMMIT);
      expect(page.reviewedCommit()).toBe(COMMIT);

      hub({ sha: OTHER });
      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();
      await settle();

      expect(page.commitInput()).toBe('');
      expect(page.reviewedCommit()).toBe(OTHER);
    });

    it('is switched off while the worker is offline', async () => {
      service['getNodeInsights'].mockResolvedValue({ ...waiting(), worker: { online: false, supports_actions: {}, config_revision: 3 } });

      expect(approval(await create())!.disabled).toBe(true);
    });
  });

  describe('a newer commit of an approved model', () => {
    const PINNED = 'a'.repeat(40);
    const NEWER = 'b'.repeat(40);
    const approvedConfig = (): NodeConfig => ({
      ...config,
      entries: [
        {
          ...config.entries[0],
          overrides: {
            ...config.entries[0].overrides,
            extra_args: ['--trust-remote-code', `--revision=${PINNED}`, `--code-revision=${PINNED}`],
          },
        },
      ],
    });
    const hub = (sha: string) =>
      vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: true, json: async () => ({ sha }) }));
    afterEach(() => vi.unstubAllGlobals());
    beforeEach(() => {
      service['getRemoteCodeRejection'] = vi.fn().mockResolvedValue({ commit: null });
      service['rejectRemoteCodeCommit'] = vi.fn().mockResolvedValue({ commit: NEWER });
    });

    it('offers the newer commit with a link to the changes, and keeps the pinned one until it is approved', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      const root = await create();
      await settle();

      expect(root.textContent).toContain('A newer commit of this model is available');
      const links = Array.from(root.querySelectorAll<HTMLAnchorElement>('.banner--approval a')).map((a) => a.href);
      expect(links).toContain(`https://huggingface.co/org/a/compare/${PINNED}...${NEWER}`);
      expect(fixture.componentInstance.editing()).toBe(false);
    });

    it('pins the newer commit in the draft only when the admin approves it', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      await create();
      await settle();
      const page = fixture.componentInstance;

      page.approveNewerCommit();

      const lines = page.adv()!.values['extra_args'].split('\n');
      expect(lines).toEqual(expect.arrayContaining(['--trust-remote-code', `--revision=${NEWER}`, `--code-revision=${NEWER}`]));
      expect(lines).not.toContain(`--revision=${PINNED}`);
      expect(page.newerCommitPinned()).toBe(true);
    });

    it('offers to approve or reject the new commit', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      const root = await create();
      await settle();

      const buttons = Array.from(root.querySelectorAll<HTMLButtonElement>('.banner--approval .approval-row button'));
      expect(buttons.map((b) => b.textContent!.trim())).toEqual(['Approve new commit', 'Reject new commit']);
    });

    it('stops offering the commit for good once it is rejected, for every admin', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      const root = await create();
      await settle();

      await fixture.componentInstance.rejectNewerCommit();
      fixture.detectChanges();

      expect(service['rejectRemoteCodeCommit']).toHaveBeenCalledWith('org/a', NEWER);
      expect(root.textContent).not.toContain('A newer commit of this model is available');
    });

    it('does not offer a commit that was rejected before', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      service['getRemoteCodeRejection'].mockResolvedValue({ commit: NEWER });
      const root = await create();
      await settle();

      expect(root.textContent).not.toContain('A newer commit of this model is available');
    });

    it('offers a commit that is newer than the one that was rejected', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      service['getRemoteCodeRejection'].mockResolvedValue({ commit: 'c'.repeat(40) });
      const root = await create();
      await settle();

      expect(root.textContent).toContain('A newer commit of this model is available');
    });

    it('keeps the banner and says so when the decision cannot be saved', async () => {
      hub(NEWER);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      service['rejectRemoteCodeCommit'].mockRejectedValue(new Error('down'));
      const root = await create();
      await settle();

      await fixture.componentInstance.rejectNewerCommit();
      fixture.detectChanges();

      expect(root.textContent).toContain('A newer commit of this model is available');
      expect(root.textContent).toContain('The decision could not be saved');
    });

    it('says nothing while the pinned commit is the newest', async () => {
      hub(PINNED);
      service['getNodeConfig'].mockResolvedValue(approvedConfig());
      const root = await create();
      await settle();

      expect(root.textContent).not.toContain('A newer commit of this model is available');
    });
  });

  describe('several measured tensor-parallel sizes', () => {
    const twoSizes = () => {
      const base = insight();
      const four = base.calibration.results![0];
      const two = {
        ...four,
        tp: 2,
        active: false,
        kv_min_mb: 2048,
        kv_max_mb: 8192,
        pairs: [
          { kv_mb: 2048, max_model_len: 4096, measured: true },
          { kv_mb: 8192, max_model_len: 65536, measured: true },
        ],
      };
      return insights([{ ...base, calibration: { ...base.calibration, results: [two, four] } }]);
    };

    const withRecommendation = (settings: Record<string, unknown>) => {
      const model = twoSizes().models[0];
      const best = { benchmark_id: 7, throughput: 52.3, settings, recorded_at: null };
      return insights([
        {
          ...model,
          configured: false,
          benchmark: { best_eligible: best, best_observed: best, current: {}, eligible_for_comparison: true },
        },
      ]);
    };

    it('starts a model without a placement on the recommended size, with the limits that size measured', async () => {
      // The size in use measured 1 to 4 GB; the recommended one measured 2 to 8 GB.
      service['getNodeInsights'].mockResolvedValue(
        withRecommendation({ tensor_parallel_size: 2, kv_cache_memory_bytes: '8G', max_model_len: 16384 }),
      );
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(fixture.componentInstance.draft()).toEqual({ tp: 2, kvGb: 8, ctx: 16384 });
    });

    it('starts on the size in use when the recommendation names a size that was not measured', async () => {
      service['getNodeInsights'].mockResolvedValue(
        withRecommendation({ tensor_parallel_size: 8, kv_cache_memory_bytes: '8G', max_model_len: 16384 }),
      );
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      // Its window ends at 4 GB, and the context follows the curve of that size.
      expect(fixture.componentInstance.draft()).toEqual({ tp: 4, kvGb: 4, ctx: 16384 });
    });

    it('offers every size and starts on the one that is placed', async () => {
      service['getNodeInsights'].mockResolvedValue(twoSizes());
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelectorAll('[role="radio"]').length).toBe(2);
      expect(fixture.componentInstance.draft()!.tp).toBe(4);
    });

    it('moves the KV cache and the context into what the other size measured', async () => {
      service['getNodeInsights'].mockResolvedValue(twoSizes());
      await create();
      const page = fixture.componentInstance;
      page.startEdit();

      page.setTp(2);

      expect(page.draft()!.tp).toBe(2);
      expect(page.window()).toEqual({ min: 2, max: 8 });
      expect(page.draft()!.kvGb).toBe(4);
      expect(page.draft()!.ctx).toBeLessThanOrEqual(65536);
      page.setTp(4);
      expect(page.draft()!.tp).toBe(4);
      expect(page.window()).toEqual({ min: 1, max: 4 });
    });

    it('shows the size that is placed when viewing, not the smallest one', async () => {
      service['getNodeInsights'].mockResolvedValue(twoSizes());
      await create();

      expect(fixture.componentInstance.result()!.tp).toBe(4);
    });
  });

  describe('the configuration card', () => {
    const gpus = [0, 1, 2, 3].map((index) => ({ index, name: 'A100', total_mb: 40960, used_mb: 100 }));
    const withBenchmark = (settings: Record<string, unknown>) => {
      const best = { benchmark_id: 7, throughput: 52.3, settings, recorded_at: null, ttft_s: 0.47, latency_s: 5.5 };
      return insights([
        insight({
          benchmark: { best_eligible: best, best_observed: best, current: {}, eligible_for_comparison: true },
        }),
      ]);
    };

    it('shows memory use against the GPUs of the size and what is left', async () => {
      service['getNodeInsights'].mockResolvedValue({ ...insights([insight()]), gpus });
      const root = await create();

      // The measured 41.2 GB already hold 4 GB of KV cache on each of 4 GPUs of 40 GB, the cache chosen too.
      expect(root.textContent).toContain('40.2 of 160 GB');
      expect(root.textContent).toContain('119.8 GB free');
      expect(root.textContent).toContain('4 GPUs · 160 GB');
    });

    it('replaces the cache of the measurement by the chosen one instead of adding it', async () => {
      service['getNodeInsights'].mockResolvedValue({ ...insights([insight()]), gpus });
      const root = await create();

      fixture.componentInstance.startEdit();
      fixture.componentInstance.setKv(2);
      fixture.detectChanges();

      // 41.2 GB, less 4 GB on each of 4 GPUs, plus 2 GB on each of 4 GPUs.
      expect(root.textContent).toContain('32.2 of 160 GB');
    });

    it('keeps the measured total when it is not known which cache it holds', async () => {
      const calibrated = insight();
      const older = {
        ...calibrated,
        calibration: {
          ...calibrated.calibration,
          results: calibrated.calibration.results.map(({ measured_kv_mb: _unknown, ...rest }) => rest),
        },
      };
      service['getNodeInsights'].mockResolvedValue({ ...insights([older]), gpus });
      const root = await create();

      fixture.componentInstance.startEdit();
      fixture.componentInstance.setKv(2);
      fixture.detectChanges();

      expect(root.textContent).toContain('40.2 of 160 GB');
    });

    it('shows the time to first token and the response time of a benchmark that ran this placement', async () => {
      service['getNodeInsights'].mockResolvedValue(
        withBenchmark({ tensor_parallel_size: 4, kv_cache_memory_bytes: '4G', max_model_len: 32768 }),
      );
      const root = await create();

      expect(root.textContent).toContain('52.3 tok/s');
      expect(root.textContent).toContain('0.47 s');
      expect(root.textContent).toContain('5.5 s');
      // The throughput is on the benchmark card; the figures of the placement do not repeat it.
      expect(root.textContent).not.toContain('Throughput · benchmark');
    });

    it('leaves out the benchmark figures when the benchmark ran another placement', async () => {
      service['getNodeInsights'].mockResolvedValue(
        withBenchmark({ tensor_parallel_size: 2, kv_cache_memory_bytes: '8G', max_model_len: 16384 }),
      );
      const root = await create();

      expect(root.textContent).not.toContain('Time to first token');
    });

    it('draws a scale to the end of the measured window and to the context limit', async () => {
      await create();
      const page = fixture.componentInstance;

      expect(page.kvTicks().map((t) => t.label)).toEqual(['0 GB', '1', '2', '3', '4 GB']);
      expect(page.kvTicks().at(-1)!.pct).toBe(100);
      expect(page.ctxMax()).toBe(32768);
      expect(page.ctxTicks().map((t) => t.label)).toEqual(['1k', '32k']);
      // The scale starts at the smallest context a value can take, so the thumb reaches both ends.
      expect(page.ctxPct(1024)).toBe(0);
      expect(page.ctxPct(32768)).toBe(100);
      expect(page.ctxPct(16896)).toBeCloseTo(50, 5);
      expect(page.kvBand()).toEqual({ left: 25, width: 75 });
    });

    it('draws the range in the view without a handle and adds the handle and the input while editing', async () => {
      const root = await create();
      expect(root.querySelectorAll('.sl').length).toBe(2);
      expect(root.querySelectorAll('.sl-win').length).toBe(2);
      expect(root.querySelector('.sl-thumb')).toBeNull();
      expect(root.querySelector('.sl-input')).toBeNull();

      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelectorAll('.sl-thumb').length).toBe(2);
      expect(root.querySelectorAll('.sl-input').length).toBe(2);
    });

    it('fills the track from the start of the measured window to the chosen value', async () => {
      await create();
      const page = fixture.componentInstance;

      // The window is 1 to 4 GB on a track of 4 GB, and the chosen value is 4 GB: the fill covers the window.
      expect(page.kvBand()).toEqual({ left: 25, width: 75 });
      expect(page.kvFill()).toBe(75);
    });

    it('marks the benchmark size as best and shows the current configuration while editing', async () => {
      service['getNodeInsights'].mockResolvedValue(withBenchmark({ tensor_parallel_size: 4, kv_cache_memory_bytes: '3G' }));
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelector('.best-tag')?.textContent).toContain('Best');
      expect(root.querySelector('.best-chip')?.textContent).toContain('3 GB');
      expect(root.textContent).toContain('Current configuration');
      expect(root.textContent).toContain('4 GB per GPU');
    });

    it('takes the best KV cache size when its chip is selected', async () => {
      service['getNodeInsights'].mockResolvedValue(withBenchmark({ tensor_parallel_size: 4, kv_cache_memory_bytes: '3G' }));
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      root.querySelector<HTMLButtonElement>('.best-chip')!.click();

      expect(fixture.componentInstance.draft()!.kvGb).toBe(3);
    });
  });

  describe('the advanced settings in groups', () => {
    const gpus = [0, 1].map((index) => ({ index, name: 'A100', total_mb: 40960, used_mb: 10240 }));
    const open = async (): Promise<HTMLElement> => {
      service['getNodeInsights'].mockResolvedValue({ ...insights([insight()]), gpus });
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      return root;
    };
    const page = (): NodeModel => fixture.componentInstance;

    it('shows Extra arguments before Custom settings while All engine settings is closed', async () => {
      const root = await open();

      expect(Array.from(root.querySelectorAll('h3.group')).map((h) => h.textContent!.trim())).toEqual(['Placement', 'Engine', 'Arguments']);
      const extraArguments = root.querySelector<HTMLTextAreaElement>('#adv-extra_args')!;
      const customSettings = root.querySelector('h3.subhead')!;
      expect(extraArguments.compareDocumentPosition(customSettings) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      expect(root.querySelector('.all-toggle')?.getAttribute('aria-expanded')).toBe('false');
      expect(root.textContent).toContain('can mark the calibration of this model as outdated');
      expect(root.querySelector('#adv-dtype')).toBeNull();

      Array.from(root.querySelectorAll('button')).find((b) => b.textContent?.includes('All engine settings'))!.click();
      fixture.detectChanges();

      expect(root.querySelector('#adv-dtype')).not.toBeNull();
      expect(Array.from(root.querySelectorAll('h3.group')).map((h) => h.textContent!.trim())).toContain('Memory and precision');
      expect(root.querySelectorAll('#adv-extra_args')).toHaveLength(1);
    });

    it('points the toggle of All engine settings to the right when closed and down when open', async () => {
      const root = await open();
      const toggle = (): HTMLElement => root.querySelector<HTMLElement>('.all-toggle')!;

      expect(toggle().querySelector('.pi-chevron-right')).not.toBeNull();
      expect(toggle().querySelector('.pi-chevron-down')).toBeNull();

      toggle().click();
      fixture.detectChanges();

      expect(toggle().querySelector('.pi-chevron-down')).not.toBeNull();
      expect(toggle().querySelector('.pi-chevron-right')).toBeNull();
    });

    it('narrows the list to what the filter matches and opens the lower part for it', async () => {
      const root = await open();

      page().filter.set('quant');
      fixture.detectChanges();

      expect(root.querySelector('#adv-quantization')).not.toBeNull();
      expect(root.querySelector('#adv-max_num_seqs')).toBeNull();
      page().filter.set('kv_cache_dtype');
      fixture.detectChanges();
      expect(root.querySelector('#adv-kv_cache_dtype')).not.toBeNull();
      page().filter.set('nothing matches this');
      fixture.detectChanges();
      expect(root.querySelectorAll('.row').length).toBe(0);
    });

    it('marks a set value and clears it with Use default', async () => {
      const root = await open();
      const before = page().setCount();

      expect(root.querySelectorAll('.set-dot').length).toBeGreaterThan(0);
      expect(page().isSet('min_context_fraction')).toBe(true);
      (Array.from(root.querySelectorAll('.row button.link')).find((b) =>
        b.closest('.row')!.textContent!.includes('Minimum context share'),
      ) as HTMLButtonElement).click();
      fixture.detectChanges();

      expect(page().isSet('min_context_fraction')).toBe(false);
      expect(page().advChanges().some((c) => c.includes('Minimum context share')),
      ).toBe(true);
      expect(page().setCount()).toBe(before - 1);
    });

    it('hides the reset link of a row without a value instead of removing it', async () => {
      const root = await open();
      const rows = Array.from(root.querySelectorAll('.row')).filter((r) => r.querySelector('button.link--reset'));

      expect(rows.length).toBeGreaterThan(2);
      const hidden = rows.filter((r) => r.querySelector('button.link--hidden'));
      const shown = rows.filter((r) => !r.querySelector('button.link--hidden'));
      expect(hidden.length).toBeGreaterThan(0);
      expect(shown.length).toBeGreaterThan(0);
      // The stylesheet is not applied in the test: `visibility: hidden` and the corner place of a wide row are
      // checked in the browser. Here the link must exist in every row and carry the class that hides it.
      expect(rows.every((r) => r.querySelector('button.link--reset'))).toBe(true);
    });

    it('chooses the GPUs of the model with tiles and clears the setting for all of them', async () => {
      const root = await open();
      expect(root.querySelectorAll('.gpus--compact .gpu--on').length).toBe(2);
      expect(root.textContent).toContain('30.0 GB free');

      page().toggleModelGpu(1);
      fixture.detectChanges();
      expect(page().adv()!.values['gpu_devices']).toBe('0');
      expect(root.querySelectorAll('.gpus--compact .gpu--on').length).toBe(1);

      page().toggleModelGpu(0);
      expect(page().adv()!.values['gpu_devices']).toBe('0');

      page().toggleModelGpu(1);
      expect(page().adv()!.values['gpu_devices']).toBe('');
    });

    it('shows the recommendation as a banner of the editor and applies it', async () => {
      const best = { benchmark_id: 7, throughput: 52.3, settings: { tensor_parallel_size: 4, kv_cache_memory_bytes: '2G', max_model_len: 5120 }, recorded_at: null,
      };
      service['getNodeInsights'].mockResolvedValue({
        ...insights([
          insight({ benchmark: { best_eligible: best, best_observed: best, current: { tensor_parallel_size: 4, max_model_len: 32768 }, eligible_for_comparison: true,
            },
          }),
        ]),
        gpus,
      });
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelector('.banner--rec')!.textContent).toContain('Recommended by benchmark');
      const button = (): HTMLButtonElement => root.querySelector<HTMLButtonElement>('.banner--rec button')!;
      expect(button().disabled).toBe(false);
      expect(button().textContent).toContain('Use recommendation');
      button().click();
      fixture.detectChanges();

      expect(page().draft()).toEqual({ tp: 4, kvGb: 2, ctx: 5120 });
      expect(button().disabled).toBe(true);
      expect(button().textContent).toContain('Recommendation in use');
      expect(button().querySelector('.pi-check')).not.toBeNull();

      page().setKv(1);
      fixture.detectChanges();
      expect(button().disabled).toBe(false);
      expect(button().textContent).toContain('Use recommendation');
    });

    it.each([
      ['a fractional KV size', { tensor_parallel_size: 4, kv_cache_memory_bytes: '2.5G', max_model_len: 5120 }],
      ['a context that is no multiple of 1,024', { tensor_parallel_size: 4, kv_cache_memory_bytes: '2G', max_model_len: 5000 }],
      ['a KV size above what was measured', { tensor_parallel_size: 4, kv_cache_memory_bytes: '64G', max_model_len: 5120 }],
    ])('shows the recommendation as in use after applying it with %s', async (_name, settings) => {
      const best = { benchmark_id: 7, throughput: 52.3, settings, recorded_at: null };
      service['getNodeInsights'].mockResolvedValue({
        ...insights([
          insight({ benchmark: { best_eligible: best, best_observed: best, current: { tensor_parallel_size: 4, max_model_len: 32768 }, eligible_for_comparison: true,
            },
          }),
        ]),
        gpus,
      });
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      const button = (): HTMLButtonElement => root.querySelector<HTMLButtonElement>('.banner--rec button')!;
      button().click();
      fixture.detectChanges();
      // The editor takes whole GB inside the measured range and contexts in steps of 1,024; that counts as applied.
      expect(button().disabled).toBe(true);
      expect(button().textContent).toContain('Recommendation in use');
    });

    it('offers batch values of a benchmark that the stored entry does not set, and puts them in the editor', async () => {
      const best = { benchmark_id: 7, throughput: 52.3, settings: { max_num_seqs: 64, max_num_batched_tokens: 4096 }, recorded_at: null };
      service['getNodeInsights'].mockResolvedValue({
        ...insights([
          insight({ benchmark: { best_eligible: best, best_observed: best, current: { max_num_seqs: 64, max_num_batched_tokens: 4096 }, eligible_for_comparison: true,
            },
          }),
        ]),
        gpus,
      });
      const root = await create();

      // The lane runs the winner already; the stored entry does not, so the page still recommends it.
      expect(root.querySelector('.banner--rec-view')!.textContent).toContain('64 parallel requests · 4096 batched tokens');

      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      page().adv.set({
        ...page().adv()!,
        values: { ...page().adv()!.values, extra_args: '--foo\n--max-num-batched-tokens=2048\n--max-num-seqs=8' },
      });
      const button = (): HTMLButtonElement => root.querySelector<HTMLButtonElement>('.banner--rec button')!;
      expect(button().disabled).toBe(false);
      button().click();
      fixture.detectChanges();

      // A flag in the extra arguments would win over the dedicated field in the launch command, so it is replaced and last.
      expect(page().adv()!.values['max_num_seqs']).toBe('64');
      expect(page().adv()!.values['extra_args']).toBe('--foo\n--max-num-seqs=64\n--max-num-batched-tokens=4096');
      expect(button().disabled).toBe(true);

      // The dedicated field alone is not enough while another value is in force.
      page().adv.set({ ...page().adv()!, values: { ...page().adv()!.values, extra_args: '--max-num-seqs=8\n--max-num-batched-tokens=4096' },
      });
      fixture.detectChanges();
      expect(button().disabled).toBe(false);
    });
  });

  describe('the current configuration while editing', () => {
    const side = (root: HTMLElement): string => root.querySelector('[aria-labelledby="cur-title"]')!.textContent!;

    it('keeps showing what is stored while values change and shows the new values after a save', async () => {
      service['getNodeInsights'].mockResolvedValue({ ...insights([insight()]), gpus: [{ index: 0, name: 'A', total_mb: 40960, used_mb: 0 }],
      });
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      const before = side(root);
      expect(before).toContain('4 GB per GPU');
      expect(before).toContain('32,768 tokens');

      fixture.componentInstance.setKv(2);
      fixture.componentInstance.setCtx(5120);
      fixture.detectChanges();

      expect(side(root)).toBe(before);
      expect(fixture.componentInstance.draft()).toEqual({ tp: 4, kvGb: 2, ctx: 5120 });
      // The tiles under the sliders follow the draft.
      expect(root.querySelector('.tiles')!.textContent).not.toBe('');
      expect(fixture.componentInstance.figures()).not.toEqual(fixture.componentInstance.savedFigures());
    });

    it('is not shown for a model that has no stored placement yet', async () => {
      service['getNodeInsights'].mockResolvedValue(insights([insight({ row: false, configured: false })]));
      service['getNodeConfig'].mockResolvedValue({ ...config, entries: [] });
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelector('[aria-labelledby="cur-title"]')).toBeNull();
    });

    it('uses the full width while editing a model with neither a stored placement nor a benchmark', async () => {
      service['getNodeInsights'].mockResolvedValue(insights([insight({ row: false, configured: false })]));
      service['getNodeConfig'].mockResolvedValue({ ...config, entries: [] });
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelector('.grid')!.classList).toContain('grid--single');
      expect(root.querySelectorAll('.grid > .stack').length).toBe(1);
    });

    it('keeps the right column while editing a model that has a stored placement', async () => {
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();

      expect(root.querySelector('.grid')!.classList).not.toContain('grid--single');
      expect(root.querySelector('[aria-labelledby="cur-title"]')).not.toBeNull();
    });
  });

  describe('what happens around a save', () => {
    const page = (): NodeModel => fixture.componentInstance;

    it('does not call a save failed when only the reload afterwards failed', async () => {
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      page().setAdv('max_num_seqs', '16');
      service['getNodeConfig'].mockRejectedValue({ status: 502, error: { error: 'bad gateway' } });

      await page().save();
      fixture.detectChanges();

      expect(service['replaceNodeConfig']).toHaveBeenCalledTimes(1);
      expect(page().failure()).toBeNull();
      expect(page().editing()).toBe(false);
      expect(page().notice()!.title).toBe('Saved');
      expect(page().notice()!.text).toContain('could not load them again');
    });

    it('does not call a started calibration failed when the status cannot be read again', async () => {
      service['getNodeInsights'].mockResolvedValue(
        insights([insight({ calibration: { status: 'not_calibrated', reason: null, results: [] } })]),
      );
      await create();
      service['getNodeInsights'].mockRejectedValue(new Error('down'));

      await page().calibrate();

      expect(page().calibrationError()).toBeNull();
      expect(page().notice()!.title).toBe('Calibration started');
    });

    it('drops the editor, its notices and its errors when another model is opened', async () => {
      const root = await create();
      root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
      fixture.detectChanges();
      page().setKv(2);
      page().setAdv('quantization', 'gptq');
      expect(page().editing()).toBe(true);

      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();

      expect(page().modelName()).toBe('org/b');
      expect(page().editing()).toBe(false);
      expect(page().draft()).toBeNull();
      expect(page().adv()).toBeNull();
      expect(page().notice()).toBeNull();
    });

    it('does not keep another model waiting for a stop that is still pending', async () => {
      service['getNodeInsights'].mockResolvedValue(insights([insight({ calibrating: true })]));
      await create();
      let late: (value: unknown) => void = () => undefined;
      service['stopCalibration'].mockReturnValue(new Promise((resolve) => (late = resolve)));

      void page().stopCalibration();
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(page().calibrationStopping()).toBe(true);

      query.next(convertToParamMap({ model: 'org/b' }));
      await settle();
      expect(page().calibrationStopping()).toBe(false);
      expect(page().stopAsk()).toBe(false);

      // The answer for the model left comes late and leaves the new page as it is.
      late({ was_active: true });
      await settle();
      expect(page().calibrationStopping()).toBe(false);
      expect(page().notice()).toBeNull();
    });

    it('keeps the answer of the newest load when an earlier one arrives late', async () => {
      await create();
      let late: (value: unknown) => void = () => undefined;
      service['getNodeInsights'].mockReturnValueOnce(new Promise((resolve) => (late = resolve)));
      service['getNodeInsights'].mockResolvedValueOnce(insights([insight({ model_name: 'org/b' })]));

      query.next(convertToParamMap({ model: 'org/b' }));
      query.next(convertToParamMap({ model: 'org/b', again: '1' }));
      await settle();
      late(insights([insight({ model_name: 'org/old' })]));
      await settle();

      expect(page().insights()!.models[0].model_name).toBe('org/b');
      expect(page().loading()).toBe(false);
    });
  });

  it('keeps a right column while editing even for a model without a benchmark', async () => {
    const root = await create();
    expect(root.querySelector('.grid--single')).not.toBeNull();

    root.querySelector<HTMLElement>('.head button.btn-primary')!.click();
    fixture.detectChanges();

    expect(root.querySelector('.grid--single')).toBeNull();
    expect(root.querySelector('[aria-labelledby="cur-title"]')).not.toBeNull();
  });
});
