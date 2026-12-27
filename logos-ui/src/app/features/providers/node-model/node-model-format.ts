import { NodeConfigEntry } from '../../../shared/models/node-config.model';

const UNITS_GB: Record<string, number> = { K: 1 / 1024 / 1024, M: 1 / 1024, G: 1, T: 1024 };

/** A KV cache size ("4G", "4096M", bytes) in GB; null if it is no size. */
export function kvToGb(value: unknown): number | null {
  if (typeof value === 'number') {
    // A number is bytes, like a bare numeric string and like the field name says.
    return Number.isFinite(value) && value > 0 ? value / 1024 ** 3 : null;
  }
  const match = /^(\d+(?:\.\d+)?)\s*([KMGT])?B?$/i.exec(String(value ?? '').trim());
  if (!match) {
    return null;
  }
  const amount = Number(match[1]);
  if (!match[2]) {
    // A bare number is bytes, as vLLM reads it.
    return amount / 1024 ** 3;
  }
  return amount * UNITS_GB[match[2].toUpperCase()];
}

export function formatGb(gb: number | null | undefined): string {
  if (gb === null || gb === undefined || !Number.isFinite(gb)) {
    return '–';
  }
  return `${Number.isInteger(gb) ? gb : gb.toFixed(1)} GB`;
}

export function mbToGb(mb: number | null | undefined): number | null {
  return typeof mb === 'number' && Number.isFinite(mb) ? mb / 1024 : null;
}

export function formatTokens(tokens: unknown): string {
  const n = Number(tokens);
  return Number.isFinite(n) && n > 0 ? n.toLocaleString('en-US') : '–';
}

export function formatSeconds(seconds: number | null | undefined): string {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? `${Math.round(seconds * 10) / 10} s` : '–';
}

/** "TP 4 · KV 3 GB per GPU · context 32768", from the placement keys. */
export function describePlacement(settings: Record<string, unknown>): string {
  const parts: string[] = [];
  if (settings['tensor_parallel_size'] != null) {
    parts.push(`TP ${settings['tensor_parallel_size']}`);
  }
  const kv = kvToGb(settings['kv_cache_memory_bytes']);
  if (kv !== null) {
    parts.push(`KV ${formatGb(kv)} per GPU`);
  }
  if (settings['max_model_len'] != null) {
    parts.push(`context ${settings['max_model_len']}`);
  }
  return parts.join(' · ');
}

/** A stored entry: capability and overrides read as one set of settings. */
export function entrySettings(entry: NodeConfigEntry | undefined): Record<string, unknown> {
  return { ...(entry?.overrides ?? {}), ...(entry?.capability ?? {}) };
}

/** The batch values a benchmark run can recommend besides the placement. */
export const BATCHING_KEYS = ['max_num_seqs', 'max_num_batched_tokens'] as const;

/** The extra-argument flags that carry a batch value, and the setting each one overrides. */
export const BATCHING_FLAGS: Record<(typeof BATCHING_KEYS)[number], string> = {
  max_num_seqs: '--max-num-seqs',
  max_num_batched_tokens: '--max-num-batched-tokens',
};

/**
 * The value of a flag in a list of extra arguments, in either spelling; null when absent.
 * The launch command gives the last occurrence precedence, so the last one is read.
 */
export function flagValueOf(args: readonly unknown[] | null | undefined, flag: string): string | null {
  const list = (args ?? []).map(String);
  let value: string | null = null;
  for (let i = 0; i < list.length; i++) {
    if (list[i] === flag) {
      value = list[i + 1]?.trim() || null;
    } else if (list[i].startsWith(flag + '=')) {
      value = list[i].slice(flag.length + 1).trim() || null;
    }
  }
  return value;
}

/** The flag that lets vLLM run the custom modeling code of a repository. */
export const TRUST_REMOTE_CODE_FLAG = '--trust-remote-code';

/** A full Git commit hash, the only revision an approval of custom code can pin. */
export const COMMIT_HASH = /^[0-9a-f]{40}$/;

/** The flags that pin the repository, and the code in it, to the commit that was reviewed. */
export const REVISION_FLAG = '--revision';
export const CODE_REVISION_FLAG = '--code-revision';

// vLLM accepts dashes and underscores in option names. Leave values intact.
function codeOption(arg: string): string {
  const [name] = arg.split('=', 1);
  return name.replaceAll('_', '-') + arg.slice(name.length);
}

function remoteCodeSource(settings: Record<string, unknown>) {
  const args = settings['extra_args'];
  if (!Array.isArray(args)) return null;
  const flags = args.map((arg) => codeOption(String(arg)));
  const inline = flags.some((arg) => arg.startsWith(TRUST_REMOTE_CODE_FLAG + '='));
  if (!inline && !flags.includes(TRUST_REMOTE_CODE_FLAG)) return null;
  const revision = flagValueOf(flags, REVISION_FLAG) ?? '';
  const candidate = COMMIT_HASH.test(revision) ? revision : '';
  return { candidate, approved: !inline && !!candidate && flagValueOf(flags, CODE_REVISION_FLAG) === candidate };
}

/** Each source must have its own approval, even when the other source masks its arguments. */
export function remoteCodeReview(entry: NodeConfigEntry | undefined) {
  const sources = entry ? [entry.capability, entry.overrides].map(remoteCodeSource) : [];
  const pending = sources.find((source) => source && !source.approved);
  return {
    required: !!pending,
    candidate: pending?.candidate ?? '',
    approved: pending ? '' : sources.find((source) => source?.approved)?.candidate ?? '',
  };
}

/** Keep the effective argument list. Imported capability arguments mask overrides, but saves require overrides. */
export function approveRemoteCode(entry: NodeConfigEntry, commit: string): NodeConfigEntry {
  const args = entrySettings(entry)['extra_args'];
  if (!Array.isArray(args) || !COMMIT_HASH.test(commit)) return entry;
  const kept: string[] = [];
  for (let i = 0; i < args.length; i++) {
    const option = codeOption(String(args[i])).split('=', 1)[0];
    if (option === REVISION_FLAG || option === CODE_REVISION_FLAG) {
      if (!String(args[i]).includes('=') && !String(args[i + 1]).startsWith('--')) i++;
    } else if (option !== TRUST_REMOTE_CODE_FLAG) {
      kept.push(args[i]);
    }
  }
  const capability = { ...entry.capability };
  delete capability['extra_args'];
  const extra_args = [...kept, REVISION_FLAG + '=' + commit, CODE_REVISION_FLAG + '=' + commit, TRUST_REMOTE_CODE_FLAG];
  return { ...entry, capability, overrides: { ...entry.overrides, extra_args } };
}

/** The commit that the lines of extra arguments pin as revision, or '' for none or no full hash. */
export function pinnedCommit(lines: string): string {
  const value = flagValueOf(
    lines
      .split('\n')
      .map((line) => line.trim())
      .filter((line) => line !== ''),
    REVISION_FLAG,
  );
  return value !== null && COMMIT_HASH.test(value) ? value : '';
}

/**
 * The extra arguments with the approval of custom code set or removed. Allowing pins the reviewed commit as revision
 * and code revision, so changed code of the repository does not run under the approval; removing it keeps the pin.
 */
export function withRemoteCodeApproval(lines: string, allowed: boolean, commit: string): string {
  if (!allowed) {
    return withBareFlag(lines, TRUST_REMOTE_CODE_FLAG, false);
  }
  const pinned = withFlag(withFlag(lines, REVISION_FLAG, commit), CODE_REVISION_FLAG, commit);
  return withBareFlag(pinned, TRUST_REMOTE_CODE_FLAG, true);
}

/** Whether the lines of extra arguments carry the flag on a line of its own, the spelling the worker reads. */
export function hasBareFlag(lines: string, flag: string): boolean {
  return lines.split('\n').some((line) => line.trim() === flag);
}

/** The extra arguments as lines of text with the flag on a line of its own, or without any spelling of it. */
export function withBareFlag(lines: string, flag: string, on: boolean): string {
  const kept = lines
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '' && line !== flag && !line.startsWith(flag + '='));
  return (on ? [...kept, flag] : kept).join('\n');
}

/** The extra arguments as lines of text, with the flag set to the value last and no other copy of it. */
export function withFlag(lines: string, flag: string, value: number | string): string {
  const kept: string[] = [];
  const list = lines
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '');
  for (let i = 0; i < list.length; i++) {
    if (list[i] === flag) {
      i++;
    } else if (!list[i].startsWith(flag + '=')) {
      kept.push(list[i]);
    }
  }
  return [...kept, `${flag}=${value}`].join('\n');
}

/**
 * What the stored entry sets. The extra arguments come after the dedicated setting in the launch command,
 * so a batch flag there is the value in force and stands in place of the dedicated value.
 */
export function storedSettings(entry: NodeConfigEntry | undefined): Record<string, unknown> {
  const settings = { ...entrySettings(entry) };
  const args = Array.isArray(settings['extra_args']) ? settings['extra_args'] : [];
  for (const key of BATCHING_KEYS) {
    const value = flagValueOf(args, BATCHING_FLAGS[key]);
    if (value !== null) {
      settings[key] = value;
    }
  }
  return settings;
}

/** What a benchmark run recommends, in words: the placement and the batch values it recorded. */
export function describeRecommendation(settings: Record<string, unknown>): string {
  const parts = [describePlacement(settings)].filter((part) => part !== '');
  if (settings['max_num_seqs'] != null) {
    parts.push(`${settings['max_num_seqs']} parallel requests`);
  }
  if (settings['max_num_batched_tokens'] != null) {
    parts.push(`${settings['max_num_batched_tokens']} batched tokens`);
  }
  return parts.join(' · ');
}

/** What the entry sets besides TP, KV cache and context, as text per key. */
export function advancedSettings(entry: NodeConfigEntry | undefined): { key: string; value: string }[] {
  const placed = new Set(['tensor_parallel_size', 'kv_cache_memory_bytes', 'max_model_len']);
  return Object.entries(entrySettings(entry))
    .filter(([key]) => !placed.has(key))
    .map(([key, value]) => ({
      key,
      value: typeof value === 'object' && value !== null ? JSON.stringify(value) : String(value),
    }))
    .sort((a, b) => a.key.localeCompare(b.key));
}

/** TP, KV cache and context of a placement as figures for the tiles of a page. */
export function placementFigures(values: Record<string, unknown> | null | undefined): { value: string; caption: string }[] {
  if (!values) {
    return [];
  }
  const out: { value: string; caption: string }[] = [];
  const tp = Number(values['tensor_parallel_size']);
  if (tp > 0) {
    out.push({ value: `TP ${tp}`, caption: tp === 1 ? 'Tensor parallel · 1 GPU' : `Tensor parallel · ${tp} GPUs` });
  }
  const kv = kvToGb(values['kv_cache_memory_bytes']);
  if (kv !== null) {
    out.push({ value: formatGb(kv), caption: 'KV cache per GPU' });
  }
  const ctx = Number(values['max_model_len']);
  if (ctx > 0) {
    out.push({ value: `${formatTokens(ctx)} tokens`, caption: 'Max. context length' });
  }
  return out;
}
