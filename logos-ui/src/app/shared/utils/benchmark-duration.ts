/** Display benchmark timings in milliseconds below one second and seconds above it. */
export function formatBenchmarkDuration(milliseconds: number | null | undefined): string {
  if (milliseconds == null || !Number.isFinite(milliseconds) || milliseconds < 0) return '—';
  if (milliseconds > 0 && milliseconds < 1) return '<1 ms';
  if (milliseconds < 1000) return `${Math.round(milliseconds)} ms`;
  const seconds = milliseconds / 1000;
  return `${Number(seconds.toFixed(seconds < 100 ? 1 : 0))} s`;
}

/** Retain a recorded difference when both values would round to the same label. */
export function benchmarkDurationPair(
  before: number | null | undefined, after: number | null | undefined,
): [string, string] {
  const start = formatBenchmarkDuration(before), end = formatBenchmarkDuration(after);
  if (before == null || after == null || before === after || start !== end || start === '—') return [start, end];
  const seconds = before >= 1000;
  const scale = seconds ? 1000 : 1;
  const unit = seconds ? 's' : 'ms';
  // Increase precision only until the displayed values differ, down to nanoseconds.
  for (let digits = 1; digits <= (seconds ? 9 : 6); digits++) {
    const left = Number((before / scale).toFixed(digits)), right = Number((after / scale).toFixed(digits));
    if (left !== right) return [`${left} ${unit}`, `${right} ${unit}`];
  }
  return [start, end];
}

export function formatBenchmarkIssue(issue: string): string {
  // Historical comparisons store this diagnostic, including its values, as text.
  const match = /^p95 request latency increased from (\S+) to (\S+) ms$/.exec(issue);
  if (!match) return issue;
  const before = Number(match[1]), after = Number(match[2]);
  if (!Number.isFinite(before) || !Number.isFinite(after)) return issue;
  const [start, end] = benchmarkDurationPair(before, after);
  return `p95 request latency increased from ${start} to ${end}`;
}
