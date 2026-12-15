import { notificationBody, notificationExternalUrl, notificationPreview, notificationTarget } from './notification-target';
import { AppNotification } from './notification.service';

describe('Benchmark notification timings', () => {
  const timing = 'Median 115228 → 115228 ms, p95 1.25e+05 → 900 ms (baseline #40 → result).';
  const notice = (body: string, payload: unknown = null) => ({ type: 'benchmark_result_ready', body, payload } as AppNotification);

  it('uses the recorded precision for close comparisons and leaves the saved report intact', () => {
    const event = notice(timing, { baseline_median_latency_ms: 115228.1, median_latency_ms: 115228.2 });
    expect(notificationBody(event)).toBe('Median 115.2281 s → 115.2282 s, p95 125 s → 900 ms (baseline #40 → result).');
    expect(event.body).toBe(timing);
    expect(notificationBody(notice(timing))).toBe('Median 115 s → 115 s, p95 125 s → 900 ms (baseline #40 → result).');
  });

  it('formats a stored p95 comparison inside the report or failure preview, preserving unrelated prose', () => {
    const reason = 'Selection failed: p95 request latency increased from 64876 to 115228 ms.';
    const event = notice(reason + ' Preparation timed out after 65000 ms.', { status: 'failed', reason });
    const display = 'Selection failed: p95 request latency increased from 64.9 s to 115 s.';
    expect(notificationBody(event)).toBe(display + ' Preparation timed out after 65000 ms.');
    expect(notificationPreview(event).summary).toBe(display);
  });

  it('preserves already formatted timings, throughput reports and other kinds of notifications', () => {
    const body = 'Median 900 ms → 52.9 s, p95 2 s → 1.9 s. 42.3 tok/s.';
    expect(notificationBody(notice(body))).toBe(body);
    expect(notificationBody({ ...notice(timing), type: 'deployment' })).toBe(timing);
  });
});

describe('Linked benchmark result in a session report', () => {
  const data = { model_id: 1, benchmark_id: 62, baseline_id: 62, selection_policy: 'end_to_end_latency_v1',
    rounds: 2, successful_configurations: 9, production_adoption: null };
  const body = 'Test worker · 9 successful configurations\nBenchmark completed.\nProduction settings restored.\n'
    + 'Benchmark #62. Median 38647.7 → 38647.7 ms, p95 56482.6 → 56482.6 ms (baseline → result). No parameter changes.';
  const note = (payload: unknown, text = body) => ({ type: 'benchmark_result_ready', body: text, payload } as AppNotification);

  it('distinguishes all measurements from the selection outcome of the reported round in historical and new bodies', () => {
    const expected = 'Test worker · 9 successful measurements across 2 rounds\nBenchmark completed.\n'
      + 'No new settings adopted. Production settings restored.\nRound baseline #62. Median 38.6 s, p95 56.5 s. '
      + 'No qualifying trial was recorded in this round.';
    expect(notificationBody(note(data))).toBe(expected);
    expect(notificationBody(note(data, expected))).toBe(expected);
    expect(notificationTarget(note(data))?.queryParams.benchmark).toBe(62);
  });

  it.each([[0, 'No trial completed in this round.'], [1, 'The measured trial did not qualify in this round.'],
    [4, 'None of the 4 measured trials qualified in this round.']] as const)('uses the linked round trial count when available (%s)', (count, label) => {
    expect(notificationBody(note({ ...data, measured_trial_count: count }))).toContain(label);
  });

  it('does not infer adoption, a round count or a round winner from incomplete historical fields or identical timings', () => {
    const result = notificationBody(note({ benchmark_id: 62 }));
    expect(result).toContain('9 successful measurements\n');
    expect(result).toContain('Median 38.6 s → 38.6 s');
    expect(result).toContain('Parameter changes were not recorded for this result.');
    expect(result).not.toContain('No new settings adopted');
    expect(result).not.toContain('qualified');
    expect(notificationBody(note({ ...data, selection_policy: undefined }))).not.toContain('qualifying');
    expect(notificationBody(note({ production_adoption: null }, 'Benchmark completed.'))).toBe('Benchmark completed.\nNo new settings adopted.');
  });

  it.each(['interrupted_recovery', 'recovery_required'])('keeps recovery pending for %s despite the historical boilerplate', status => {
    const event = note({ ...data, status }, `Status: ${status}. Production settings restored.`);
    expect(notificationBody(event)).toContain('worker recovery');
    expect(notificationBody(event)).toContain('No new settings adopted.');
    expect(notificationBody(event)).not.toContain('Production settings restored.');
    expect(notificationBody(note({}, `Status: ${status}.\nProduction settings restored.\nAdditional details.`)))
      .not.toContain('restored');
  });

  it('does not substitute rounded values from a different linked result, including adoption-failure reports', () => {
    const payload = { benchmark_id: 62, baseline_median_latency_ms: 115228.1, median_latency_ms: 115228.2 };
    expect(notificationBody(note(payload, 'Benchmark #63. Median 115228 → 115228 ms (baseline → result).')))
      .toBe('Benchmark #63. Median 115 s → 115 s (baseline → result).');
    expect(notificationBody(note(payload, 'Worker · Benchmark #63 · Max sequences 8\nMedian 115228 → 115228 ms (baseline #40 → result).')))
      .toContain('Median 115 s → 115 s');
  });

  it('attributes recorded candidate changes to their own baseline and preserves the other session outcomes', () => {
    const event = note({ ...data, baseline_id: 59, changes: [{ parameter: 'max_num_seqs', before: 4, after: 8 }],
      production_adoption: { benchmark_id: 57 } }, 'Last interruption: capacity unavailable.\n'
      + 'Worker confirmed configuration from benchmark #57 on the running lane.\n'
      + 'Benchmark #62. Median 52916 → 38647.7 ms (baseline → result). max_num_seqs: 4 → 8.');
    expect(notificationBody(event)).toBe('Last interruption: capacity unavailable.\n'
      + 'Worker confirmed configuration from benchmark #57 on the running lane.\n'
      + 'Benchmark #62 compared with round baseline #59. Median 52.9 s → 38.6 s (baseline → result). Max sequences: 4 → 8.');
  });
});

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
    expect(notificationPreview(record)).toEqual({ title: 'Nightly finished · Worker', summary: 'No new settings adopted' });
    expect(record.body).toBe(fullReport);
  });

  it('separates the adopted settings from the measurement linked by the report', () => {
    const record = item({ status: 'completed', model_id: 1, benchmark_id: 12, production_adoption: { benchmark_id: 11 } });
    expect(notificationPreview(record).summary).toBe('Adopted settings from #11');
    expect(notificationTarget(record)?.queryParams.benchmark).toBe(12);
  });

  it('uses the recorded outcome for interruptions and historical records with no adoption field', () => {
    expect(notificationPreview(item({ status: 'interrupted_recovered' })).summary).toBe('Worker recovered');
    expect(notificationPreview(item({ status: 'completed', successful_configurations: 4 })).summary).toBe('4 successful measurements');
    expect(notificationPreview(item(null)).summary).toBe('3 successful measurements');
  });

  it.each([[0, '0 successful measurements'], [1, '1 successful measurement'], [12, '12 successful measurements']])(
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
        title: 'Nightly window ended', summary: '5 successful measurements',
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


describe('Remote-code approval notifications', () => {
  const notice = (payload: unknown) => ({ type: 'trust_remote_code_required', payload } as AppNotification);

  it('opens the model page of the worker that waits for the approval', () => {
    expect(notificationTarget(notice({ provider_id: 7, model: 'acme/custom' }))).toEqual({
      commands: ['/providers', 7, 'models'],
      queryParams: { model: 'acme/custom' },
      label: 'Review model',
    });
  });

  it('offers no link when the payload does not name a worker and a model', () => {
    expect(notificationTarget(notice({ model: 'acme/custom' }))).toBeNull();
    expect(notificationTarget(notice({ provider_id: 7 }))).toBeNull();
    expect(notificationTarget(notice(null))).toBeNull();
  });
});


describe('Newer-commit notifications', () => {
  it('opens the model page of the worker that runs the pinned commit', () => {
    const item = { type: 'trust_remote_code_update', payload: { provider_id: 7, model: 'acme/custom' } } as AppNotification;
    expect(notificationTarget(item)).toEqual({
      commands: ['/providers', 7, 'models'],
      queryParams: { model: 'acme/custom' },
      label: 'Review newer commit',
    });
  });
});

describe('Deployment notification target', () => {
  const planId = '6f1c1d2e-3b4a-4c5d-8e9f-0a1b2c3d4e5f';
  const deployment = (type: string, payload: unknown) => ({ type, payload } as AppNotification);

  it('opens the deployment of the plan, for a success and for a failure', () => {
    for (const type of ['deployment', 'deployment_failed']) {
      expect(notificationTarget(deployment(type, { plan_id: planId, number: 12 })))
        .toEqual({ commands: ['/deployments', planId], queryParams: {}, label: 'View details' });
    }
  });

  it('still links an older per-step notification that has no deployment number', () => {
    expect(notificationTarget(deployment('deployment', { plan_id: planId }))?.label).toBe('View details');
  });

  it('offers no link without a plan id of the expected form', () => {
    expect(notificationTarget(deployment('deployment', null))).toBeNull();
    expect(notificationTarget(deployment('deployment', { plan_id: '../settings' }))).toBeNull();
  });
});
