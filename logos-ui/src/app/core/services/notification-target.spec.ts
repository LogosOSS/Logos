import { notificationBody, notificationExternalUrl, notificationPreview, notificationTarget } from './notification-target';
import { AppNotification } from './notification.service';

describe('Benchmark notification destinations', () => {
  const notification = (payload: unknown) => ({ type: 'benchmark_result_ready', payload } as AppNotification);
  it('supports captured results and historical benchmark notifications', () => {
    expect(notificationTarget(notification({ model_id: 1, benchmark_id: 124, best_benchmark_id: 115 }))?.queryParams.benchmark).toBe(124);
    expect(notificationTarget(notification({ model_id: 1, best_benchmark_id: 115 }))?.queryParams.benchmark).toBe(115);
  });
  it.each([null, {}, { model_id: 1 }, { model_id: 1, benchmark_id: null, best_benchmark_id: 115 }, { model_id: -1, benchmark_id: 3 },
    { model_id: 1, benchmark_id: 'https://example.com' }, { model_id: 1, benchmark_id: 1.5 }])(
    'does not navigate using missing or invalid identifiers: %j', payload => {
      expect(notificationTarget(notification(payload))).toBeNull();
    });
});

describe('Gated model notification destinations', () => {
  const notification = (payload: unknown) => ({ type: 'gated_model_requested', payload } as AppNotification);
  it('points at the model page on Hugging Face', () => {
    expect(notificationExternalUrl(notification({ model: 'meta-llama/llama-3.1-8b' }))).toBe(
      'https://huggingface.co/meta-llama/llama-3.1-8b',
    );
  });
  it.each([
    null, {}, { model: null }, { model: 42 }, { model: '' },
    { model: 'no-slash' }, { model: 'a/b/c' }, { model: 'x y/z' },
    { model: 'https://huggingface.co/x/y' }, { model: 'x@y/z' }, { model: 'x/y?redirect=1' },
    { model: 'x/y\nHost: evil.example' },
  ])('does not open a URL for a malformed model name: %j', payload => {
    expect(notificationExternalUrl(notification(payload))).toBeNull();
  });
  it('ignores other notification types', () => {
    expect(notificationExternalUrl({ type: 'batch_job_finished', payload: { model: 'x/y' } } as AppNotification)).toBeNull();
  });
});

it('explains recovery in historical notifications without changing their destination', () => {
  const item = { type: 'benchmark_result_ready', body: 'Worker: 3 successful configurations. Status: interrupted_recovered.', payload: { model_id: 1, benchmark_id: 127 } } as AppNotification;
  expect(notificationBody(item)).toContain('Benchmark interrupted; worker configuration recovered.');
  expect(notificationTarget(item)?.queryParams.benchmark).toBe(127);
});


describe('Nightly notification previews', () => {
  const fullReport = 'Worker · 3 successful configurations\nBenchmark completed.\nProduction settings restored.';
  const item = (payload: unknown) => ({ type: 'benchmark_result_ready', title: 'Nightly benchmark finished', body: fullReport, payload } as AppNotification);

  it('summarizes existing reports while preserving the original body', () => {
    const record = item({ status: 'completed', provider_name: 'Worker', production_adoption: null });
    expect(notificationPreview(record)).toEqual({ title: 'Nightly finished · Worker', summary: 'No settings adopted' });
    expect(record.body).toBe(fullReport);
  });

  it('separates the adopted settings from the measurement linked by the report', () => {
    const record = item({ status: 'completed', model_id: 1, benchmark_id: 12, production_adoption: { benchmark_id: 11 } });
    expect(notificationPreview(record).summary).toBe('Adopted settings from #11');
    expect(notificationTarget(record)?.queryParams.benchmark).toBe(12);
  });

  it('uses the recorded outcome for interruptions and historical records with no adoption field', () => {
    expect(notificationPreview(item({ status: 'window_closed_below_half' })).summary).toBe('Maintenance window ended');
    expect(notificationPreview(item({ status: 'interrupted_recovered' })).summary).toBe('Worker recovered');
    expect(notificationPreview(item({ status: 'completed', successful_configurations: 4 })).summary).toBe('4 successful configurations');
    expect(notificationPreview(item(null)).summary).toBe(fullReport);
  });
});
