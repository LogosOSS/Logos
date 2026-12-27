import { benchmarkDurationPair, formatBenchmarkDuration, formatBenchmarkIssue } from './benchmark-duration';

describe('benchmark duration formatting', () => {
  it('uses milliseconds below a second and rounds longer responses to a readable precision', () => {
    expect([null, 0, 0.3, 780, 1000, 52916, 64876, 100000, 115228].map(formatBenchmarkDuration))
      .toEqual(['—', '0 ms', '<1 ms', '780 ms', '1 s', '52.9 s', '64.9 s', '100 s', '115 s']);
  });

  it('keeps small changes visible when compact values coincide', () => {
    expect(benchmarkDurationPair(1000, 1001)).toEqual(['1 s', '1.001 s']);
    expect(benchmarkDurationPair(777.1, 777.2)).toEqual(['777.1 ms', '777.2 ms']);
    expect(benchmarkDurationPair(900, 1200)).toEqual(['900 ms', '1.2 s']);
    expect(benchmarkDurationPair(null, 1200)).toEqual(['—', '1.2 s']);
    expect(benchmarkDurationPair(115228, undefined)).toEqual(['115 s', '—']);
    expect(benchmarkDurationPair(115110.001, 115180.004)).toEqual(['115.1 s', '115.2 s']);
    expect(benchmarkDurationPair(115228, 115228)).toEqual(['115 s', '115 s']);
  });

  it('formats stored p95 timings while preserving other diagnostic text', () => {
    expect(formatBenchmarkIssue('p95 request latency increased from 64876 to 115228 ms'))
      .toBe('p95 request latency increased from 64.9 s to 115 s');
    expect(formatBenchmarkIssue('p95 request latency increased from 1000 to 1001 ms'))
      .toBe('p95 request latency increased from 1 s to 1.001 s');
    expect(formatBenchmarkIssue('No comparison baseline was recorded')).toBe('No comparison baseline was recorded');
  });
});
