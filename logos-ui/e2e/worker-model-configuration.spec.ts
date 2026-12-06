import { expect, test, type Page } from '@playwright/test';

const model = { id: 501, name: 'example/model' };
const workers = [
  { id: 71, pair: 901, name: 'Example worker A' },
  { id: 83, pair: 905, name: 'Example worker B' },
];
const secondWorker = workers[1];
const secondWorkerButton = /Example worker B/;
const replicas = [
  { lane_id: 'alpha', configuration: { tensor_parallel_size: 2, kv_cache_memory: 2 * 1024 ** 3, max_model_len: 16384 } },
  { lane_id: 'beta', configuration: { tensor_parallel_size: 1, max_model_len: 8192 } },
];

/** Workers can serve the same catalog model with different numbers of active lanes. */
async function workerConfiguration(page: Page, serving: boolean) {
  const pairs = workers.map(worker => ({
    model_id: model.id, model_name: model.name, provider_id: worker.id, provider_name: worker.name,
    model_provider_id: worker.pair, provider_type: 'logosnode', endpoint_configured: true, authentication_configured: true,
  }));
  const saved = serving ? { max_num_seqs: 8 } : { max_num_seqs: 8, tensor_parallel_size: 2, kv_cache_memory_bytes: '3G', max_model_len: 4096 };
  const secondLanes = serving ? replicas : [];
  await page.route('**/api/logosdb/get_model', route => route.fulfill({ json: model }));
  await page.route('**/api/logosdb/model_benchmarks', route => route.fulfill({ json: { benchmarks: [], pairs, runs: [] } }));
  await page.route('**/api/logosdb/model_benchmarks/limits', route => route.fulfill({ json: { gpu_count: 2 } }));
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
        calibrating: false, calibration: { status: 'not_calibrated', reason: null, results: [] }, benchmark: null,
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
  await page.goBack();
  await expect(selectedWorker).toHaveAttribute('aria-pressed', 'true');
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await edit.click();
  await editor.getByRole('button', { name: 'Cancel' }).click();

  const settings = page.getByRole('table', { name: 'Serving settings' });
  await expect(settings.locator('thead th')).toHaveText(['Setting', 'Configured', 'Reported · alpha', 'Reported · beta']);
  await expect(settings.getByRole('row', { name: /Tensor parallel size/ }).locator('td')).toHaveText(['Automatic', '2', '1']);
  await expect(settings.getByRole('row', { name: /KV cache per GPU/ }).locator('td')).toHaveText(['Automatic', '2 GB', 'Not reported']);
  await expect(settings.getByRole('row', { name: /Max\. context length/ }).locator('td')).toHaveText(['Automatic', '16,384 tokens', '8,192 tokens']);
  await page.getByRole('link', { name: 'View performance' }).click();
  await expect(selectedWorker).toHaveAttribute('aria-pressed', 'true');
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
});

test('a configured model with no live lane links back to the same worker', async ({ page }) => {
  await workerConfiguration(page, false);
  await page.goto(`/providers/${secondWorker.id}/models?model=${encodeURIComponent(model.name)}`);
  await expect(page.getByText('No active lane')).toBeVisible();
  const settings = page.getByRole('table', { name: 'Serving settings' });
  await expect(settings.getByRole('row', { name: /KV cache per GPU/ })).toHaveText(/KV cache per GPU\s*3 GB\s*—/);
  await page.getByRole('link', { name: 'View performance' }).click();
  const deployment = page.getByRole('region', { name: 'Currently deployed', exact: true });
  await expect(deployment.getByRole('heading', { name: secondWorker.name })).toBeVisible();
  await expect(deployment.getByText('Configured · no active replica', { exact: true })).toBeVisible();
  await deployment.getByRole('link', { name: 'Edit configuration' }).click();
  await expect(page.getByRole('region', { name: 'Save changes' })).toBeVisible();
});
