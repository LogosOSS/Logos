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

describe('License review notification destinations', () => {
  it('sends the Logos admin to the model-request listing', () => {
    const target = notificationTarget({ type: 'model_license_review', payload: { model: 'a/b' } } as AppNotification);
    expect(target?.commands).toEqual(['/models']);
    expect(target?.queryParams.tab).toBe('requests');
    expect(target?.label).toBe('Review license');
  });
  it('sends a team app admin to the team, on its Models tab', () => {
    const target = notificationTarget(
      { type: 'team_model_license_review', payload: { model: 'a/b', team_id: 7 } } as AppNotification);
    expect(target?.commands).toEqual(['/teams', 7]);
    expect(target?.queryParams).toEqual({ tab: 'models' });
    expect(target?.label).toBe('Review license');
  });
  it('falls back to the team list when no team was captured', () => {
    const target = notificationTarget(
      { type: 'team_model_license_review', payload: { model: 'a/b' } } as AppNotification);
    expect(target?.commands).toEqual(['/teams']);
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
    expect(notificationPreview(item({ status: 'interrupted_recovered' })).summary).toBe('Worker recovered');
    expect(notificationPreview(item({ status: 'completed', successful_configurations: 4 })).summary).toBe('4 successful configurations');
    expect(notificationPreview(item(null)).summary).toBe('3 successful configurations');
  });

  it.each([[0, '0 successful configurations'], [1, '1 successful configuration'], [12, '12 successful configurations']])(
    'shows the window end and the captured count (%s), keeping the link to the measured run', (count, summary) => {
      const record = item({ status: 'window_closed_below_half', successful_configurations: count,
        provider_name: 'Example Worker', model_id: 1, benchmark_id: 17, production_adoption: null });
      expect(notificationPreview(record)).toEqual({ title: 'Nightly window ended · Example Worker', summary });
      expect(notificationTarget(record)?.queryParams.benchmark).toBe(17);
    },
  );

  it.each(['Worker: 5 successful configurations. Status: window_closed_below_half.',
    'Worker · 5 successful configurations\nWindow closed below half.\nProduction settings restored.'])(
    'summarizes historical window stops without asserting a recovery', body => {
      expect(notificationPreview({ ...item(null), body })).toEqual({
        title: 'Nightly window ended', summary: '5 successful configurations',
      });
    },
  );

  it.each([undefined, null, -1, 0.5, '8'])('does not invent a successful count for %s', count => {
    const record = { ...item({ status: 'window_closed_below_half', successful_configurations: count }), body: 'Production settings restored.' };
    expect(notificationPreview(record)).toEqual({ title: 'Nightly window ended', summary: 'Last run stopped early' });
    expect(notificationPreview({ ...record, payload: null }).summary).toBeNull();
  });

  it.each([null, { status: 'new_status' }])('keeps the first useful body line when the status is missing or unknown', payload => {
    const record = { ...item(payload), body: 'Nightly benchmark finished\r\n\r\nThe worker returned a partial report.\nAdditional measurements follow.' };
    expect(notificationPreview(record)).toEqual({ title: record.title, summary: 'The worker returned a partial report.' });
  });

  it('keeps a long recorded failure reason in the preview ahead of the configuration count', () => {
    const reason = 'The worker could not reload the model because its available GPU memory changed during the benchmark.';
    const record = item({ status: 'adoption_failed', reason: `  ${reason}\nMore details`, successful_configurations: 2 });
    expect(notificationPreview(record).summary).toBe(reason);
    expect(notificationPreview(item({ status: 'failed', reason: ' ', interruption_reason: 'Connection lost' })).summary).toBe('Connection lost');
  });
});
