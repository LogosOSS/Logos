import { describe, expect, it } from 'vitest';

import {
  advancedSettings,
  approveRemoteCode,
  BATCHING_FLAGS,
  flagValueOf,
  describePlacement,
  describeRecommendation,
  entrySettings,
  formatGb,
  formatSeconds,
  formatTokens,
  hasBareFlag,
  pinnedCommit,
  remoteCodeReview,
  withRemoteCodeApproval,
  kvToGb,
  mbToGb,
  storedSettings,
  withBareFlag,
  withFlag,
} from './node-model-format';

describe('node model formatting', () => {
  it('reads KV cache sizes with and without a unit', () => {
    expect(kvToGb('4G')).toBe(4);
    expect(kvToGb('4096M')).toBe(4);
    expect(kvToGb('2.5g')).toBe(2.5);
    expect(kvToGb('4194304K')).toBe(4);
    expect(kvToGb('1T')).toBe(1024);
    expect(kvToGb('4294967296')).toBe(4);
    expect(kvToGb(4294967296)).toBe(4);
    expect(kvToGb(3)).toBeCloseTo(0, 6);
    expect(kvToGb(Number.NaN)).toBeNull();
  });

  it('refuses what is not a size', () => {
    expect(kvToGb('lots')).toBeNull();
    expect(kvToGb(undefined)).toBeNull();
    expect(kvToGb(0)).toBeNull();
  });

  it('formats sizes, tokens and times, and dashes what is missing', () => {
    expect(formatGb(4)).toBe('4 GB');
    expect(formatGb(3.456)).toBe('3.5 GB');
    expect(formatGb(null)).toBe('–');
    expect(mbToGb(2048)).toBe(2);
    expect(mbToGb(null)).toBeNull();
    expect(formatTokens(32768)).toBe('32,768');
    expect(formatTokens(undefined)).toBe('–');
    expect(formatSeconds(54.64)).toBe('54.6 s');
    expect(formatSeconds(null)).toBe('–');
  });

  it('describes a placement from whatever keys are set', () => {
    expect(
      describePlacement({ tensor_parallel_size: 4, kv_cache_memory_bytes: '3G', max_model_len: 32768 }),
    ).toBe('TP 4 · KV 3 GB per GPU · context 32768');
    expect(describePlacement({ tensor_parallel_size: 2 })).toBe('TP 2');
    expect(describePlacement({})).toBe('');
  });

  it('reads capability and overrides of an entry as one set, capability first', () => {
    const entry = {
      model_name: 'org/a',
      capability: { tensor_parallel_size: 2, min_context_fraction: 0.5 },
      overrides: { tensor_parallel_size: 1, quantization: 'awq', chat_template_kwargs: { a: 1 } },
    };
    expect(entrySettings(entry)).toMatchObject({ tensor_parallel_size: 2, quantization: 'awq' });
    expect(entrySettings(undefined)).toEqual({});
    expect(advancedSettings(entry)).toEqual([
      { key: 'chat_template_kwargs', value: '{"a":1}' },
      { key: 'min_context_fraction', value: '0.5' },
      { key: 'quantization', value: 'awq' },
    ]);
  });
});

describe('the batch flags of an entry', () => {
  it('reads either spelling of a flag from the extra arguments', () => {
    expect(flagValueOf(['--max-num-batched-tokens=2048', '--foo'], '--max-num-batched-tokens')).toBe('2048');
    expect(flagValueOf(['--foo', '--max-num-seqs', '8'], '--max-num-seqs')).toBe('8');
    expect(flagValueOf(['--foo'], '--max-num-seqs')).toBeNull();
    expect(flagValueOf(undefined, '--max-num-seqs')).toBeNull();
    // The launch command gives the last occurrence precedence.
    expect(flagValueOf(['--max-num-seqs=64', '--max-num-seqs=8'], '--max-num-seqs')).toBe('8');
    expect(flagValueOf(['--max-num-seqs', '64', '--max-num-seqs', '8'], '--max-num-seqs')).toBe('8');
    expect(flagValueOf(['--max-num-seqs=64', '--max-num-seqs', '8'], '--max-num-seqs')).toBe('8');
  });

  it('are part of the stored settings, and a flag in the extra arguments is the value in force', () => {
    const entry = {
      model_name: 'm',
      capability: {},
      overrides: { max_num_seqs: 64, extra_args: ['--max-num-batched-tokens=2048', '--max-num-seqs=8'] },
    };

    expect(storedSettings(entry as never)).toMatchObject({ max_num_seqs: '8', max_num_batched_tokens: '2048' });
    expect(storedSettings({ model_name: 'm', capability: {}, overrides: { max_num_seqs: 64 } } as never)['max_num_seqs']).toBe(64);
    expect(storedSettings({ model_name: 'm', capability: {}, overrides: {} } as never)['max_num_batched_tokens']).toBeUndefined();
  });

  it('are set once and last in the lines of the extra arguments, whatever spelling was there', () => {
    const tokens = BATCHING_FLAGS['max_num_batched_tokens'];
    expect(withFlag('--foo\n--max-num-batched-tokens=2048', tokens, 4096)).toBe('--foo\n--max-num-batched-tokens=4096');
    expect(withFlag('--max-num-batched-tokens\n2048\n--foo', tokens, '4096')).toBe('--foo\n--max-num-batched-tokens=4096');
    expect(withFlag('--max-num-seqs=8\n--foo', BATCHING_FLAGS['max_num_seqs'], 64)).toBe('--foo\n--max-num-seqs=64');
    expect(withFlag('', tokens, 4096)).toBe('--max-num-batched-tokens=4096');
  });

  it('is named with the placement of a recommendation', () => {
    expect(describeRecommendation({ tensor_parallel_size: 1, max_num_seqs: 64, max_num_batched_tokens: 4096 })).toBe(
      'TP 1 · 64 parallel requests · 4096 batched tokens',
    );
    expect(describeRecommendation({ max_num_seqs: 64 })).toBe('64 parallel requests');
  });

  it('sets a flag without a value on a line of its own and removes every spelling of it', () => {
    expect(withBareFlag('--foo', '--trust-remote-code', true)).toBe('--foo\n--trust-remote-code');
    expect(withBareFlag('--trust-remote-code\n--trust-remote-code', '--trust-remote-code', true)).toBe('--trust-remote-code');
    expect(withBareFlag('--trust-remote-code=true\n--foo', '--trust-remote-code', true)).toBe('--foo\n--trust-remote-code');
    expect(withBareFlag('--foo\n--trust-remote-code', '--trust-remote-code', false)).toBe('--foo');
    expect(withBareFlag('', '--trust-remote-code', false)).toBe('');
  });

  it('reads a flag only when it stands on a line of its own', () => {
    expect(hasBareFlag('--foo\n  --trust-remote-code ', '--trust-remote-code')).toBe(true);
    expect(hasBareFlag('--trust-remote-code=true', '--trust-remote-code')).toBe(false);
    expect(hasBareFlag('', '--trust-remote-code')).toBe(false);
  });
});

describe('approval of custom code', () => {
  const commit = 'b'.repeat(40);

  it('requires review for a trust flag with a value even if both revisions match', () => {
    const extra_args = ['--trust_remote_code=false', '--revision=' + commit, '--code-revision=' + commit];
    const entry = { model_name: 'org/a', capability: {}, overrides: { extra_args } };
    expect(remoteCodeReview(entry)).toEqual({ required: true, candidate: commit, approved: '' });
    expect(approveRemoteCode(entry, commit).overrides['extra_args']).toEqual([
      '--revision=' + commit, '--code-revision=' + commit, '--trust-remote-code',
    ]);
  });

  it('requires a separate pair of pins in each source of custom code arguments', () => {
    const pinned = ['--trust-remote-code', '--revision=' + commit, '--code-revision=' + commit];
    const entry = {
      model_name: 'org/a',
      capability: { extra_args: pinned },
      overrides: { extra_args: ['--trust_remote_code', '--revision', commit] },
    };
    expect(remoteCodeReview(entry)).toEqual({ required: true, candidate: commit, approved: '' });
    expect(remoteCodeReview(approveRemoteCode(entry, commit))).toEqual({ required: false, candidate: '', approved: commit });
  });

  it('preserves the effective imported arguments and placement when saving the approval', () => {
    const args = ['--trust_remote_code', '--revision=main', '--code_revision', 'old', '--flag=value_with_underscores'];
    const entry = {
      model_name: 'org/a',
      capability: { tensor_parallel_size: 2, extra_args: args },
      overrides: { quantization: 'awq', extra_args: ['--masked'] },
    };
    const saved = approveRemoteCode(entry, commit);
    expect(saved.capability).toEqual({ tensor_parallel_size: 2 });
    expect(saved.overrides).toEqual({
      quantization: 'awq',
      extra_args: ['--flag=value_with_underscores', '--revision=' + commit, '--code-revision=' + commit, '--trust-remote-code'],
    });
    expect(entry.capability.extra_args).toEqual(args);
    expect(entry.overrides.extra_args).toEqual(['--masked']);
    expect(approveRemoteCode(entry, 'main')).toBe(entry);
  });

  it('pins the commit as revision and code revision next to the flag, replacing other revisions', () => {
    expect(withRemoteCodeApproval('--foo\n--revision=main', true, commit).split('\n')).toEqual([
      '--foo',
      `--revision=${commit}`,
      `--code-revision=${commit}`,
      '--trust-remote-code',
    ]);
  });

  it('removes only the flag and keeps the pin', () => {
    const allowed = withRemoteCodeApproval('', true, commit);
    expect(withRemoteCodeApproval(allowed, false, commit).split('\n')).toEqual([
      `--revision=${commit}`,
      `--code-revision=${commit}`,
    ]);
  });

  it('reads a pinned full hash and nothing else', () => {
    expect(pinnedCommit(`--revision=${commit}`)).toBe(commit);
    expect(pinnedCommit(`--revision\n${commit}`)).toBe(commit);
    expect(pinnedCommit('--revision=main')).toBe('');
    expect(pinnedCommit('--revision=' + commit.slice(0, 12))).toBe('');
    expect(pinnedCommit('')).toBe('');
  });
});
