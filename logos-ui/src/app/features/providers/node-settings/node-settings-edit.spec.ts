import { describe, expect, it } from 'vitest';

import { draftErrors, initialDraft, remeasures, settingsChanges, toSettings } from './node-settings-edit';

describe('reading the settings of a node', () => {
  it('shows each stored value and leaves the rest on default', () => {
    const draft = initialDraft({
      global_extra_args: ['--a=1', '--b'],
      gpu_devices: '0,2',
      auto_reboot_on_stuck_gpu: false,
      gpu_poll_interval: 7,
      gpu_performance_score: 40,
    });

    expect(draft).toEqual({ gpuMode: 'pick', gpus: [0, 2], args: '--a=1\n--b', reboot: 'false', poll: '7', score: '40', heartbeat: '', reconnect: '', refresh: '', metrics: '' });
    expect(initialDraft({})).toEqual({ gpuMode: 'default', gpus: [], args: '', reboot: '', poll: '', score: '', heartbeat: '', reconnect: '', refresh: '', metrics: '' });
    expect(initialDraft({ gpu_devices: 'all' }).gpuMode).toBe('all');
    expect(initialDraft({ gpu_devices: 'none' }).gpuMode).toBe('none');
  });
});

describe('writing the settings of a node', () => {
  it('stores only what is set', () => {
    expect(toSettings(initialDraft({}))).toEqual({});
    expect(
      toSettings({ gpuMode: 'pick', gpus: [2, 0], args: ' --a \n\n--b ', reboot: 'true', poll: '9', score: '20', heartbeat: '', reconnect: '', refresh: '', metrics: '' }),
    ).toEqual({
      global_extra_args: ['--a', '--b'],
      gpu_devices: '0,2',
      auto_reboot_on_stuck_gpu: true,
      gpu_poll_interval: 9,
      gpu_performance_score: 20,
    });
    expect(toSettings({ gpuMode: 'all', gpus: [], args: '', reboot: '', poll: '', score: '', heartbeat: '', reconnect: '', refresh: '', metrics: '' })).toEqual({ gpu_devices: 'all' });
    expect(toSettings({ gpuMode: 'none', gpus: [], args: '', reboot: 'false', poll: '', score: '', heartbeat: '', reconnect: '', refresh: '', metrics: '' })).toEqual({
      gpu_devices: 'none',
      auto_reboot_on_stuck_gpu: false,
    });
  });

  it('round-trips what it reads', () => {
    const settings = { global_extra_args: ['--a', 'x'], gpu_devices: '1', auto_reboot_on_stuck_gpu: true, gpu_poll_interval: 3, gpu_performance_score: 40 };

    expect(toSettings(initialDraft(settings))).toEqual(settings);
  });
});

describe('the intervals of the connection to Logos', () => {
  const stored = {
    heartbeat_interval_seconds: 9,
    reconnect_backoff_seconds: 4,
    status_refresh_interval_seconds: 20,
    vllm_metrics_interval_seconds: 25,
  };

  it('are read, written and listed like the other settings', () => {
    expect(toSettings(initialDraft(stored))).toEqual(stored);
    expect(initialDraft(stored)).toMatchObject({ heartbeat: '9', reconnect: '4', refresh: '20', metrics: '25' });
    expect(settingsChanges({}, { heartbeat_interval_seconds: 9 })).toEqual(['Heartbeat interval: default → 9']);
  });

  it('are checked against their own limit', () => {
    const draft = (over: object) => ({ ...initialDraft({}), ...over });

    expect(draftErrors(draft({ heartbeat: '15', reconnect: '300', refresh: '300', metrics: '1' }))).toEqual({});
    expect(draftErrors(draft({ heartbeat: '16' }))['heartbeat_interval_seconds']).toContain('15');
    expect(draftErrors(draft({ reconnect: '0' }))['reconnect_backoff_seconds']).toBeDefined();
    expect(draftErrors(draft({ refresh: '301' }))['status_refresh_interval_seconds']).toBeDefined();
    expect(draftErrors(draft({ metrics: '1.5' }))['vllm_metrics_interval_seconds']).toBeDefined();
  });
});

describe('checking the settings of a node', () => {
  const draft = (over: object = {}) => ({ ...initialDraft({}), ...over });

  it('accepts an untouched draft and valid values', () => {
    expect(draftErrors(draft())).toEqual({});
    expect(draftErrors(draft({ args: '--a\n--b value\n--c=1', poll: '300' }))).toEqual({});
    expect(draftErrors(draft({ args: '--max-num-seqs\n8' }))).toEqual({});
  });

  it('names what is wrong with each field', () => {
    const errors = draftErrors(draft({ gpuMode: 'pick', args: 'stray', poll: '0' }));

    expect(Object.keys(errors).sort()).toEqual(['global_extra_args', 'gpu_devices', 'gpu_poll_interval']);
    expect(draftErrors(draft({ args: '--a=1\nvalue' }))['global_extra_args']).toBeDefined();
    expect(draftErrors(draft({ poll: '2.5' }))['gpu_poll_interval']).toBeDefined();
    expect(draftErrors(draft({ poll: '301' }))['gpu_poll_interval']).toBeDefined();
    expect(draftErrors(draft({ score: '40' }))).toEqual({});
    for (const score of ['0', '10001', '2.5', 'x']) {
      expect(draftErrors(draft({ score }))['gpu_performance_score']).toBeDefined();
    }
    expect(draftErrors(draft({ args: Array(201).fill('--a').join('\n') }))['global_extra_args']).toContain('200');
  });
});

describe('listing the changes', () => {
  it('names what differs and nothing else', () => {
    expect(settingsChanges({}, {})).toEqual([]);
    expect(
      settingsChanges(
        { gpu_devices: 'all', gpu_poll_interval: 5 },
        { gpu_devices: '0', global_extra_args: ['--a'], gpu_poll_interval: 5, auto_reboot_on_stuck_gpu: false },
      ),
    ).toEqual([
      'Global vLLM arguments: default → 1 argument(s)',
      'GPU pool: all → 0',
      'Auto-reboot: default → false',
    ]);
  });

  it('warns about re-measuring only when the global arguments change', () => {
    expect(remeasures({}, { gpu_devices: '0' })).toBe(false);
    expect(remeasures({ global_extra_args: ['--a'] }, { global_extra_args: ['--a'] })).toBe(false);
    expect(remeasures({}, { global_extra_args: ['--a'] })).toBe(true);
    expect(remeasures({ global_extra_args: ['--a'] }, {})).toBe(true);
  });
});
