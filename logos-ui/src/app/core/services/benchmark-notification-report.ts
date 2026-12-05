import { RESPONSE_TIME_POLICY } from '../../shared/models/node-config.model';
import { benchmarkDurationPair, formatBenchmarkDuration, formatBenchmarkIssue } from '../../shared/utils/benchmark-duration';

/** The producer writes six significant digits into the report and keeps the original measurements in the payload. */
function recordedLatency(reported: number, stored: unknown): number {
  return typeof stored === 'number' && Number.isFinite(stored) && Number(stored.toPrecision(6)) === reported
    ? stored : reported;
}

export function formatBenchmarkTimings(body: string, data: Record<string, unknown>, baselineOnly = false): string {
  return body.replace(/\b(Median|p95) ([\d.e+-]+) → ([\d.e+-]+) ms\b/gi, (original, label: string, left: string, right: string) => {
    const before = Number(left), after = Number(right);
    if (!Number.isFinite(before) || !Number.isFinite(after) || before < 0 || after < 0) return original;
    const field = label.toLowerCase() === 'median' ? 'median_latency_ms' : 'p95_latency_ms';
    const result = recordedLatency(after, data[field]);
    if (baselineOnly) return `${label} ${formatBenchmarkDuration(result)}`;
    const [start, end] = benchmarkDurationPair(recordedLatency(before, data[`baseline_${field}`]), result);
    return `${label} ${start} → ${end}`;
  }).replace(/\bp95 request latency increased from \S+ to \S+ ms\b/g, formatBenchmarkIssue);
}

function isCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0;
}

export function successfulMeasurements(data: Record<string, unknown>, body: string | null): string | null {
  const saved = body?.split('\n', 1)[0].match(/(?:^| · |: )(\d+) successful (?:configuration|measurement)s?\b(?: across (\d+) rounds?\b)?/i);
  const count = data['successful_configurations'] ?? (saved ? Number(saved[1]) : null);
  if (!isCount(count)) return null;
  const rounds = data['rounds'] ?? (saved?.[2] ? Number(saved[2]) : null);
  const scope = isCount(rounds) ? ` across ${rounds} round${rounds === 1 ? '' : 's'}` : '';
  return `${count} successful measurement${count === 1 ? '' : 's'}${scope}`;
}

function baselineOutcome(data: Record<string, unknown>): string {
  if (data['selection_policy'] !== RESPONSE_TIME_POLICY) return '';
  const count = data['measured_trial_count'];
  if (!isCount(count)) return 'No qualifying trial was recorded in this round.';
  if (count === 0) return 'No trial completed in this round.';
  if (count === 1) return 'The measured trial did not qualify in this round.';
  return `None of the ${count} measured trials qualified in this round.`;
}

/** The completion report describes one selected run. The session count includes other rounds. */
function storedResult(line: string, id: number, data: Record<string, unknown>): string {
  const baseline = data['baseline_id'];
  if (data['benchmark_id'] !== id || !isCount(baseline) || !baseline) {
    const timingData = data['benchmark_id'] === id ? data : {};
    return formatBenchmarkTimings(line, timingData).replace(/ No parameter changes\.$/, ' Parameter changes were not recorded for this result.');
  }
  const body = line.slice(`Benchmark #${id}.`.length).trim().replace(/(?:^| )No parameter changes\.$/, '');
  if (baseline === id) {
    const measurement = formatBenchmarkTimings(body, data, true).replace(' (baseline → result)', '')
      .replace(/ \([+-]?[\d.]+% vs\. the same-round baseline of [\d.]+ tok\/s\)/, '');
    return [`Round baseline #${id}.`, measurement, baselineOutcome(data)].filter(Boolean).join(' ');
  }
  const details = formatBenchmarkTimings(body, data)
    .replace(/\bmax_num_seqs: /g, 'Max sequences: ').replace(/\bmax_num_batched_tokens: /g, 'Max batched tokens: ')
    .replace(/\bkv_cache_dtype: /g, 'KV cache dtype: ');
  const missing = !Array.isArray(data['changes']) && line.endsWith(' No parameter changes.');
  return [`Benchmark #${id} compared with round baseline #${baseline}.`, details,
    missing ? 'Parameter changes were not recorded for this result.' : ''].filter(Boolean).join(' ');
}

export function benchmarkReportBody(body: string, data: Record<string, unknown>): string {
  const count = successfulMeasurements(data, body);
  const report = body.replace('Status: interrupted_recovered.', 'Benchmark interrupted; worker configuration recovered.')
    .replace('Status: interrupted_recovery.', 'Benchmark interrupted; worker recovery in progress.')
    .replace('Status: recovery_required.', 'Benchmark interrupted; worker recovery requires attention.');
  const lines = report.split('\n');
  if (count) lines[0] = lines[0].replace(/\b\d+ successful configurations?\b(?: across \d+ rounds?\b)?/, count);
  const status = data['status'];
  const pendingRecovery = typeof status === 'string' ? status === 'interrupted_recovery' || status === 'recovery_required'
    : /(?:^|\. )Benchmark interrupted; worker recovery (?:in progress|requires attention)\./m.test(report);
  const noAdoption = data['production_adoption'] === null;
  const failedRun = /^.* · Benchmark #(\d+)(?: · |$)/.exec(lines[0]);
  const timingData = failedRun && data['benchmark_id'] !== Number(failedRun[1]) ? {} : data;
  const rendered = lines.flatMap(line => {
    if (pendingRecovery && /(?:^|\. )Production settings restored\.$/.test(line)) {
      line = line.replace(/Production settings restored\.$/, '').trimEnd();
      if (!line) return [];
    }
    const result = /(?:^|\. )(Benchmark #(\d+)\..*)$/.exec(line);
    if (!result) return formatBenchmarkTimings(line, timingData);
    return line.slice(0, line.length - result[1].length) + storedResult(result[1], Number(result[2]), data);
  }).join('\n');
  if (!noAdoption || rendered.includes('No new settings adopted.')) return rendered;
  const restored = /(^|\. )Production settings restored\./m;
  return restored.test(rendered) ? rendered.replace(restored, '$1No new settings adopted. Production settings restored.')
    : [rendered, 'No new settings adopted.'].filter(Boolean).join('\n');
}
