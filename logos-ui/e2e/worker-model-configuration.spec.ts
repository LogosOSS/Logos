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
  const saved = serving ? { max_num_seqs: 8 } : { max_num_seqs: 8, tensor_parallel_size: 2, kv_cache_memory_bytes: '3G', max_model_len: 4096 };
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
        model_id: model.id, model_name: model.name, row: true, configured: !serving, reported: true, source: 'ui',
        calibrating: false, calibration: { status: 'not_calibrated', reason: null, results: [] },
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
  const edit = deployment.getByRole('link', { name: 'Edit configuration' });
  const selectedWorker = page.getByRole('button', { name: secondWorkerButton });
  await expect(deployment.getByRole('heading', { name: workers[0].name })).toBeVisible();
  await selectedWorker.click();
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await edit.click();
  await expect(page.getByRole('heading', { name: model.name, exact: true })).toBeVisible();
  const editor = page.getByRole('region', { name: 'Save changes' });
  await expect(editor).toBeVisible();
  await page.getByRole('button', { name: 'All engine settings' }).click();
  const helpButton = page.getByRole('button', { name: 'About Speculative decoding' });
  await helpButton.click();
  const help = page.getByRole('dialog', { name: 'Speculative decoding' });
  await expect(help.getByText('On', { exact: true })).toBeVisible();
  await expect(help.getByText('Off', { exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(helpButton).toBeFocused();
  await page.goBack();
  await expect(selectedWorker).toHaveAttribute('aria-pressed', 'true');
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await edit.click();
  await editor.getByRole('button', { name: 'Cancel' }).click();

  await page.locator('.reports > summary').click();
  const alpha = page.getByRole('region', { name: 'alpha', exact: true });
  const beta = page.getByRole('region', { name: 'beta', exact: true });
  await expect(alpha.getByText('8 → 4')).toBeVisible();
  await expect(alpha.getByText('Automatic → bfloat16')).toBeVisible();
  await expect(beta.getByText('No reported differences.')).toBeVisible();
  await expect(beta.locator('.missing-values')).toContainText('KV cache dtype');
  await expect(alpha.getByText('Tensor parallel size')).toBeHidden();
  await alpha.getByText('Show all values').click();
  await expect(alpha.getByText('Automatic → 16,384 tokens')).toBeVisible();
  await expect(beta.getByText('Tensor parallel size')).toBeHidden();
  await alpha.getByText('Show fewer values').click();
  await expect(alpha.getByText('Tensor parallel size')).toBeHidden();
  await page.getByRole('link', { name: 'View performance' }).click();
  await expect(selectedWorker).toHaveAttribute('aria-pressed', 'true');
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
});

test('a configured model with no live lane links back to the same worker', async ({ page }) => {
  await workerConfiguration(page, false);
  await page.goto(`/providers/${secondWorker.id}/models?model=${encodeURIComponent(model.name)}`);
  await expect(page.getByText('No active lane')).toBeVisible();
  await expect(page.getByRole('region', { name: 'Configuration', exact: true }).getByText('3 GB', { exact: true })).toBeVisible();
  await expect(page.locator('.lane-report')).toHaveCount(0);
  await page.getByRole('link', { name: 'View performance' }).click();
  const deployment = page.getByRole('region', { name: 'Currently deployed', exact: true });
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await expect(deployment.getByText('Configured · no active replica', { exact: true })).toBeVisible();
  await deployment.getByRole('link', { name: 'Edit configuration' }).click();
  await expect(page.getByRole('region', { name: 'Save changes' })).toBeVisible();
});

test('previews draft changes and opens the recommended benchmark for the selected worker', async ({ page }) => {
  await workerConfiguration(page, true, true);
  const modelUrl = `/providers/${secondWorker.id}/models?model=${encodeURIComponent(model.name)}`;
  for (const edit of [false, true]) {
    await page.goto(modelUrl + (edit ? '&edit=true' : ''));
    const configuration = page.getByRole('region', { name: 'Configuration', exact: true });
    await expect(configuration.getByText('8 → 16')).toBeVisible();
    if (edit) {
      await page.getByLabel('Max. parallel requests', { exact: true }).fill('6');
      await expect(configuration.getByText('6 → 16')).toBeVisible();
      await configuration.getByRole('button', { name: 'Use recommendation' }).click();
      await expect(page.getByLabel('Max. parallel requests', { exact: true })).toHaveValue('16');
      await expect(configuration.getByRole('button', { name: 'Recommendation in use' })).toBeDisabled();
    }
    await configuration.getByRole('link', { name: 'benchmark #731' }).click();
    await expect(page).toHaveURL(/models\/501\/details\?tab=performance&worker=83&benchmark=731/);
    const dialog = page.getByRole('dialog', { name: 'Benchmark #731' });
    await expect(dialog.getByText(/example\/questions.*Example worker B/)).toBeVisible();
  }
});
