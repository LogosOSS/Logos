import { describe, expect, it } from 'vitest';

import { draftErrors, ENGINE_FIELDS, initialDraft, remeasures, settingsChanges, toSettings } from './node-settings-edit';
import { NodeSettingsValues } from '../../../shared/models/node-config.model';

const engine = (over: Record<string, string> = {}) => ({
  ...Object.fromEntries(ENGINE_FIELDS.map((field) => [field.key, ''])),
  ...over,
});

describe('reading the settings of a node', () => {
  it('shows each stored value and leaves the rest on default', () => {
    const draft = initialDraft({
      global_extra_args: ['--a=1', '--b'],
      gpu_devices: '0,2',
      auto_reboot_on_stuck_gpu: false,
      prefetch_missing_models: false,
      gpu_poll_interval: 7,
      gpu_performance_score: 40,
    });

    expect(draft).toEqual({ gpuMode: 'pick', gpus: [0, 2], args: '--a=1\n--b', reboot: 'false', prefetch: 'false', poll: '7', score: '40', heartbeat: '', reconnect: '', refresh: '', metrics: '', engine: engine(), mediaListed: false });
    expect(initialDraft({})).toEqual({ gpuMode: 'default', gpus: [], args: '', reboot: '', prefetch: '', poll: '', score: '', heartbeat: '', reconnect: '', refresh: '', metrics: '', engine: engine(), mediaListed: false });
    expect(initialDraft({ gpu_devices: 'all' }).gpuMode).toBe('all');
    expect(initialDraft({ gpu_devices: 'none' }).gpuMode).toBe('none');
  });
});

describe('writing the settings of a node', () => {
  it('stores only what is set', () => {
    expect(toSettings(initialDraft({}))).toEqual({});
    expect(
      toSettings({ gpuMode: 'pick', gpus: [2, 0], args: ' --a \n\n--b ', reboot: 'true', prefetch: 'false', poll: '9', score: '20', heartbeat: '', reconnect: '', refresh: '', metrics: '', engine: engine() }),
    ).toEqual({
      global_extra_args: ['--a', '--b'],
      gpu_devices: '0,2',
      auto_reboot_on_stuck_gpu: true,
      prefetch_missing_models: false,
      gpu_poll_interval: 9,
      gpu_performance_score: 20,
    });
    expect(toSettings({ gpuMode: 'all', gpus: [], args: '', reboot: '', prefetch: '', poll: '', score: '', heartbeat: '', reconnect: '', refresh: '', metrics: '', engine: engine() })).toEqual({ gpu_devices: 'all' });
    expect(toSettings({ gpuMode: 'none', gpus: [], args: '', reboot: 'false', prefetch: '', poll: '', score: '', heartbeat: '', reconnect: '', refresh: '', metrics: '', engine: engine() })).toEqual({
      gpu_devices: 'none',
      auto_reboot_on_stuck_gpu: false,
    });
  });

  it('round-trips what it reads', () => {
    const settings = { global_extra_args: ['--a', 'x'], gpu_devices: '1', auto_reboot_on_stuck_gpu: true, prefetch_missing_models: false, gpu_poll_interval: 3, gpu_performance_score: 40 };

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

describe('the engine-wide settings of a node', () => {
  const stored = {
    disable_sleep_mode: true,
    nccl_p2p_available: true,
    sharded_checkpoint_enabled: false,
    sharded_checkpoint_convert_on_spawn: false,
    flashinfer_loglevel: 5,
    sharded_checkpoint_min_tensor_parallel_size: 4,
    sharded_checkpoint_max_file_size_bytes: 1073741824,
    nccl_debug: 'INFO',
    nccl_debug_subsys: 'INIT,COLL',
    allowed_media_domains: ['media.example.com', 'cdn.example.com'],
  };
  const draft = (over: Record<string, string>) => ({ ...initialDraft({}), engine: engine(over) });

  it('are read into text and written back unchanged', () => {
    const read = initialDraft(stored);

    expect(read.engine['allowed_media_domains']).toBe('media.example.com\ncdn.example.com');
    expect(read.engine['sharded_checkpoint_enabled']).toBe('false');
    expect(toSettings(read)).toEqual(stored);
    expect(toSettings(initialDraft({}))).toEqual({});
  });

  it('write host names one per line and trim the text', () => {
    expect(toSettings(draft({ allowed_media_domains: ' a.example.com \n\n b.example.com ', nccl_debug_subsys: ' init ' }))).toEqual({
      allowed_media_domains: ['a.example.com', 'b.example.com'],
      nccl_debug_subsys: 'init',
    });
  });

  it('name what is wrong with each field', () => {
    expect(draftErrors(draft({ flashinfer_loglevel: '10', sharded_checkpoint_min_tensor_parallel_size: '2' }))).toEqual({});
    expect(draftErrors(draft({ flashinfer_loglevel: '11' }))['flashinfer_loglevel']).toContain('10');
    expect(draftErrors(draft({ sharded_checkpoint_min_tensor_parallel_size: '1' }))['sharded_checkpoint_min_tensor_parallel_size']).toBeDefined();
    expect(draftErrors(draft({ sharded_checkpoint_max_file_size_bytes: '0' }))['sharded_checkpoint_max_file_size_bytes']).toBeDefined();
    expect(draftErrors(draft({ nccl_debug_subsys: 'INIT, COLL' }))).toEqual({});
    expect(draftErrors(draft({ nccl_debug_subsys: 'INIT,NOPE' }))['nccl_debug_subsys']).toBeDefined();
    expect(draftErrors(draft({ allowed_media_domains: 'media.example.com' }))).toEqual({});
    for (const bad of ['https://x.example', '*.example.com', 'x.example:8080', 'x.example/path']) {
      expect(draftErrors(draft({ allowed_media_domains: bad }))['allowed_media_domains']).toBeDefined();
    }
    for (const internal of ['169.254.169.254', 'localhost', 'db.internal', 'printer.local']) {
      expect(draftErrors(draft({ allowed_media_domains: internal }))['allowed_media_domains']).toContain('public host names');
    }
    expect(draftErrors(draft({ allowed_media_domains: Array(201).fill('a.example.com').join('\n') }))['allowed_media_domains']).toBeDefined();
  });

  it('read and check the Metal settings', () => {
    const metal = { memory_fraction: 0.8, use_paged_attention: false, multimodal_mode: 'auto' };

    expect(toSettings(initialDraft(metal))).toEqual(metal);
    for (const ok of ['0.5', '1', '.5', '0.05']) {
      expect(draftErrors(draft({ memory_fraction: ok }))).toEqual({});
    }
    for (const bad of ['0', '1.1', '-0.2', 'x', '1e-1', '0.5.5']) {
      expect(draftErrors(draft({ memory_fraction: bad }))['memory_fraction']).toBeDefined();
    }
    expect(remeasures({}, { use_paged_attention: true })).toBe(true);
    expect(remeasures({ multimodal_mode: 'auto' }, {})).toBe(true);
  });

  it('measure the node again only when a setting of the calibration key changes', () => {
    expect(remeasures({}, { nccl_p2p_available: true })).toBe(true);
    expect(remeasures({ disable_sleep_mode: true }, {})).toBe(true);
    expect(remeasures({}, { flashinfer_loglevel: 3, nccl_debug: 'WARN', allowed_media_domains: ['a.example.com'] })).toBe(false);
    expect(settingsChanges({}, { disable_sleep_mode: true })).toEqual(['Disable sleep mode: default → true']);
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

  it('keeps an emptied list of media hosts as an empty list, and leaves an unset list out', () => {
    const emptied = initialDraft({ allowed_media_domains: ['media.example.com'] } as NodeSettingsValues);
    emptied.engine['allowed_media_domains'] = '';
    expect(toSettings(emptied)).toEqual({ allowed_media_domains: [] });

    expect(toSettings(initialDraft({ allowed_media_domains: [] } as NodeSettingsValues))).toEqual({ allowed_media_domains: [] });
    expect(toSettings(initialDraft({}))).toEqual({});

    const typed = initialDraft({});
    typed.engine['allowed_media_domains'] = 'a.example.com';
    expect(toSettings(typed)).toEqual({ allowed_media_domains: ['a.example.com'] });
  });
});
