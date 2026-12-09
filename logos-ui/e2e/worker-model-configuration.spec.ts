import { expect, test, type Page } from '@playwright/test';

const model = { id: 501, name: 'example/model' };
const workers = [
  { id: 71, pair: 901, name: 'Example worker A' },
  { id: 83, pair: 905, name: 'Example worker B' },
];
const secondWorker = workers[1];
const secondWorkerButton = /Example worker B/;
const replicas = [
  { lane_id: 'alpha', resolved_kv_cache_dtype: 'bfloat16', configuration: { max_num_seqs: 4, kv_cache_dtype: 'auto', tensor_parallel_size: 2, kv_cache_memory: 2 * 1024 ** 3, max_model_len: 16384 } },
  { lane_id: 'beta', configuration: { max_num_seqs: 8, kv_cache_dtype: 'auto', tensor_parallel_size: 1, max_model_len: 8192 } },
];

/** Workers can serve the same catalog model with different numbers of active lanes. */
async function workerConfiguration(page: Page, serving: boolean, withBenchmark = false) {
  const pairs = workers.map(worker => ({
    model_id: model.id, model_name: model.name, provider_id: worker.id, provider_name: worker.name,
    model_provider_id: worker.pair, provider_type: 'logosnode', endpoint_configured: true, authentication_configured: true,
  }));
  const saved = { max_num_seqs: 8, tensor_parallel_size: 1, kv_cache_memory_bytes: '3G', max_model_len: 8192 };
  const secondLanes = serving ? replicas : [];
  await page.route('**/api/logosdb/get_model', route => route.fulfill({ json: model }));
  const best = { benchmark_id: 731, throughput: 48, settings: { max_num_seqs: 16 } };
  const benchmark = { ...pairs[1], id: best.benchmark_id, dataset: 'example/questions', sample_size: 10,
    configuration: { serving: best.settings }, metrics: {}, recorded_at: '2026-01-02T10:00:00Z' };
  await page.route('**/api/logosdb/model_benchmarks', route => route.fulfill({ json: { benchmarks: withBenchmark ? [benchmark] : [], pairs, runs: [] } }));
  await page.route('**/api/logosdb/model_benchmarks/datasets/metadata', route => route.fulfill({ json: {
    dataset: benchmark.dataset, subset: 'main', split: 'test', splits: [{ subset: 'main', split: 'test' }], text_columns: ['question'],
  } }));
  await page.route('**/api/logosdb/model_benchmarks/limits', route => route.fulfill({ json: { gpu_count: 2, gpu_memory_bytes: null, current: {} } }));
  await page.route('**/api/logosdb/get_model_calibration_logs', route => route.fulfill({ json: { logs: [] } }));
  await page.route('**/api/logosdb/get_model_prices', route => route.fulfill({ json: { providers: [] } }));
  await page.route('**/api/logosdb/model_benchmarks/nightly/status', route => {
    const lanes = route.request().postDataJSON().model_provider_id === secondWorker.pair ? secondLanes : replicas.slice(0, 1);
    return route.fulfill({ json: { enabled: false, deployment: {
      status: lanes.length ? 'active' : 'configured', available: lanes.length > 0, maintenance: false,
      active_replicas: lanes.length, mixed_configuration: lanes.length > 1, replicas: lanes,
      configuration: lanes[0]?.configuration ?? {}, configured_settings: saved,
    } } });
  });
  await page.route('**/api/logosdb/get_providers', route => route.fulfill({ json: workers }));
  await page.route('**/api/logosdb/node_config/get', route => {
    expect(route.request().postDataJSON().provider_id).toBe(secondWorker.id);
    return route.fulfill({ json: {
      provider_id: secondWorker.id, revision: 1, yaml_imported: false,
      entries: [{ model_name: model.name, capability: {}, overrides: saved }],
    } });
  });
  await page.route('**/api/logosdb/node_config/insights', route => {
    expect(route.request().postDataJSON().provider_id).toBe(secondWorker.id);
    return route.fulfill({ json: {
      provider_id: secondWorker.id, worker: { online: true, supports_actions: {}, config_revision: 1 }, gpus: [],
      models: [{
        model_id: model.id, model_name: model.name, row: true, configured: true, reported: true, source: 'ui',
        calibrating: false, calibration: {
          status: 'calibrated', reason: null, context_limit: 16384, results: [{
            tp: 1, active: true, kv_min_mb: 1024, kv_max_mb: 4096, pairs: [
              { kv_mb: 1024, max_model_len: 4096, measured: true },
              { kv_mb: 4096, max_model_len: 16384, measured: true },
            ],
          }],
        },
        benchmark: withBenchmark ? { best_eligible: best, best_observed: best, current: saved, eligible_for_comparison: true } : null,
        deployment: { status: serving ? 'active' : 'configured', replicas: secondLanes },
      }],
    } });
  });
}

test('opens the selected worker’s editor and returns to its performance overview', async ({ page }) => {
  await workerConfiguration(page, true);
  await page.goto(`/models/${model.id}/details?tab=performance`);
  const deployment = page.getByRole('region', { name: 'Currently deployed', exact: true });
  const edit = deployment.getByRole('link', { name: 'Edit model settings' });
  const selectedWorker = page.getByRole('button', { name: secondWorkerButton });
  await expect(deployment.getByRole('heading', { name: workers[0].name })).toBeVisible();
  await selectedWorker.click();
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await edit.click();
  await expect(page.getByRole('heading', { name: model.name, exact: true })).toBeVisible();
  const editor = page.getByRole('region', { name: 'Save changes' });
  await expect(editor).toBeVisible();
  await page.getByRole('button', { name: 'All engine settings' }).click();
  const speculativeDecoding = page.getByLabel(/Speculative decoding/);
  await expect(speculativeDecoding).toBeVisible();
  await expect(page.getByText('The vLLM speculative config as JSON', { exact: false })).toBeVisible();
  await page.goBack();
  await expect(selectedWorker).toHaveAttribute('aria-pressed', 'true');
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await edit.click();
  await editor.getByRole('button', { name: 'Cancel' }).click();

  const lanes = page.getByRole('region', { name: 'Running lanes' });
  await expect(lanes.getByText('2 active lanes · 1 differ from config')).toBeVisible();
  const alpha = lanes.locator('details[aria-label="alpha"]');
  const beta = lanes.locator('details[aria-label="beta"]');
  await alpha.locator('summary').click();
  await expect(alpha.locator('.lane-diff').filter({ hasText: 'Config: 8' }).getByText('4', { exact: true })).toBeVisible();
  const cache = alpha.locator('.lane-details > div').filter({ hasText: 'KV cache dtype' });
  await expect(cache).toContainText('bfloat16');
  await expect(cache).toContainText('Config: Automatic');
  await expect(beta.locator('.lane-details')).toBeHidden();
  await beta.locator('summary').click();
  await expect(beta.locator('.lane-state')).toHaveText('No differences reported');
  await expect(beta.locator('.missing-values')).toContainText('KV cache dtype');
  await page.getByRole('link', { name: 'View performance' }).click();
  await expect(selectedWorker).toHaveAttribute('aria-pressed', 'true');
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
});

test('a configured model with no live lane links back to the same worker', async ({ page }) => {
  await workerConfiguration(page, false);
  await page.goto(`/providers/${secondWorker.id}/models?model=${encodeURIComponent(model.name)}`);
  await expect(page.getByText('No active lane')).toBeVisible();
  const configuration = page.getByRole('region', { name: 'Configuration', exact: true });
  const cache = configuration.locator('.field-head').filter({ hasText: 'KV cache memory per GPU' });
  await expect(cache.locator('.field-value')).toHaveText(/3\s*GB/);
  await expect(page.locator('.lane-report')).toHaveCount(0);
  await page.getByRole('link', { name: 'View performance' }).click();
  const deployment = page.getByRole('region', { name: 'Currently deployed', exact: true });
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await expect(deployment.getByText('Configured · no active replica', { exact: true })).toBeVisible();
  await deployment.getByRole('link', { name: 'Edit model settings' }).click();
  await expect(page.getByRole('region', { name: 'Save changes' })).toBeVisible();
});

test('applies a recommendation to the draft and opens the exact benchmark for the selected worker', async ({ page }) => {
  await workerConfiguration(page, true, true);
  const modelUrl = `/providers/${secondWorker.id}/models?model=${encodeURIComponent(model.name)}`;
  for (const edit of [false, true]) {
    await page.goto(modelUrl + (edit ? '&edit=true' : ''));
    if (edit) {
      await page.getByLabel(/Max\. parallel requests/).fill('6');
      await page.getByRole('button', { name: 'Use recommendation' }).click();
      await expect(page.getByLabel(/Max\. parallel requests/)).toHaveValue('16');
      await expect(page.getByRole('button', { name: 'Recommendation in use' })).toBeDisabled();
    } else {
      await expect(page.getByText('Recommendation not in use')).toBeVisible();
    }
    await page.getByRole('link', { name: 'benchmark #731', exact: true }).click();
    await expect(page).toHaveURL(/models\/501\/details\?tab=performance&worker=83&benchmark=731/);
    const dialog = page.getByRole('dialog', { name: 'Benchmark #731' });
    await expect(dialog.getByText(/example\/questions.*Example worker B/)).toBeVisible();
  }
});
