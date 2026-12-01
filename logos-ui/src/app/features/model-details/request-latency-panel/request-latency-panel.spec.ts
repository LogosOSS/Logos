import { TestBed } from '@angular/core/testing';

import { RequestLatencyPanel, formatDelayMs } from './request-latency-panel';
import { StatisticsService } from '../../statistics/services/statistics.service';
import type {
  RequestLatencyRow,
  RequestLatencyScope,
  RequestLatencyStats,
} from '../../statistics/services/request-latency.models';

const row = (over: Partial<RequestLatencyRow> = {}): RequestLatencyRow => ({
  modelId: 1,
  modelName: 'Example Reasoner',
  providerId: 2,
  providerName: 'Example Worker A',
  local: true,
  reasoningEffort: null,
  requestCount: 10,
  errorCount: 0,
  queueP50Ms: 12,
  queueP95Ms: 52_000,
  upstreamP50Ms: 900,
  upstreamP95Ms: 2_400,
  ttftSamples: 10,
  ttftP50Ms: 400,
  ttftP95Ms: 53_000,
  timeline: {
    samples: 10,
    logosP50Ms: 12,
    logosP95Ms: 52_000,
    providerFirstP50Ms: 600,
    providerFirstP95Ms: 900,
    afterFirstP50Ms: 2_500,
    afterFirstP95Ms: 55_000,
  },
  ...over,
});

const SCOPE: RequestLatencyScope = {
  teamId: null,
  userId: null,
  providerId: null,
  apiKeyId: null,
  modelIds: [],
};

describe('formatDelayMs', () => {
  it('shows milliseconds below a second and seconds from a second on', () => {
    expect(formatDelayMs(12.4)).toBe('12 ms');
    expect(formatDelayMs(999)).toBe('999 ms');
    expect(formatDelayMs(1000)).toBe('1.0 s');
    expect(formatDelayMs(52_340)).toBe('52.3 s');
  });

  it('shows a dash when the figure is missing', () => {
    expect(formatDelayMs(null)).toBe('—');
    expect(formatDelayMs(undefined)).toBe('—');
    expect(formatDelayMs(Number.NaN)).toBe('—');
  });
});

describe('RequestLatencyPanel', () => {
  let calls: Array<{ start: string; end: string; scope: RequestLatencyScope }>;
  let respond: (stats: RequestLatencyStats) => void;
  let reject: (err: unknown) => void;

  beforeEach(() => {
    calls = [];
    TestBed.configureTestingModule({
      imports: [RequestLatencyPanel],
      providers: [
        {
          provide: StatisticsService,
          useValue: {
            getRequestLatencyStats: (start: string, end: string, scope: RequestLatencyScope) => {
              calls.push({ start, end, scope });
              return new Promise<RequestLatencyStats>((res, rej) => {
                respond = res;
                reject = rej;
              });
            },
          },
        },
      ],
    });
  });

  function create() {
    const fixture = TestBed.createComponent(RequestLatencyPanel);
    fixture.componentRef.setInput('start', '2026-10-19T00:00:00.000Z');
    fixture.componentRef.setInput('end', '2026-10-19T12:00:00.000Z');
    fixture.componentRef.setInput('scope', SCOPE);
    fixture.detectChanges();
    return fixture;
  }

  async function render(rows: RequestLatencyRow[]) {
    const fixture = create();
    respond({ range: { start: '', end: '' }, rows });
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it('retains a deleted provider alongside an active provider in both comparisons', async () => {
    const fixture = await render([row(), row({ providerId: null, providerName: null })]);
    expect(fixture.nativeElement.textContent).toContain('Unknown provider');
    fixture.componentInstance.chosenDimension.set('effort');
    fixture.detectChanges();
    expect(fixture.componentInstance.groups().map(group => group.label)).toEqual(['Example Worker A', 'Unknown provider']);
  });

  it('shows both percentiles on a shared scale for each phase and reports the timed sample', async () => {
    const timeline = { ...row().timeline!, samples: 8, logosP50Ms: 20, logosP95Ms: 80 };
    const fixture = await render([
      row({ timeline }),
      row({ providerId: 3, providerName: 'Example Worker B', timeline: { ...timeline, logosP95Ms: 40 } }),
    ]);
    expect(calls).toEqual([
      { start: '2026-10-19T00:00:00.000Z', end: '2026-10-19T12:00:00.000Z', scope: SCOPE },
    ]);
    const root: HTMLElement = fixture.nativeElement;
    expect(Array.from(root.querySelectorAll('h3'), el => el.textContent)).toEqual([
      'Logos latency', 'Provider TTFT', 'Response tail',
    ]);
    const logos = root.querySelector('.phase')!;
    const positions = Array.from(logos.querySelectorAll<HTMLElement>('.point'), el => el.style.getPropertyValue('--position'));
    expect(positions).toEqual(['25%', '100%', '25%', '50%']);
    expect(logos.querySelector('.plot')?.textContent).toMatch(/P50\s+20 ms\s*P95\s+80 ms/);
    expect(root.querySelector('.row-label')?.textContent).toContain('8 / 10 timed');
    expect(root.querySelectorAll('.dot')).toHaveLength(12);
  });

  it('compares workers at a fixed effort and efforts at a fixed worker without another request', async () => {
    const workerB = { providerId: 3, providerName: 'Example Worker B' };
    const fixture = await render([
      row({ ...workerB, reasoningEffort: 'high' }), row({ reasoningEffort: 'high' }),
      row({ ...workerB, reasoningEffort: 'low' }), row({ reasoningEffort: 'low' }),
    ]);
    const root: HTMLElement = fixture.nativeElement;
    const select = root.querySelector('select')!;
    const names = () => Array.from(root.querySelectorAll('.row-label strong'), el => el.textContent);
    const choose = (label: string) => {
      select.value = Array.from(select.options).find(option => option.text === label)!.value;
      select.dispatchEvent(new Event('change'));
      fixture.detectChanges();
    };
    expect(select.selectedOptions[0].text).toBe('low');
    expect(names()).toEqual(['Example Worker A', 'Example Worker B']);
    choose('high');
    expect(fixture.componentInstance.group()?.rows.every(row => row.reasoningEffort === 'high')).toBe(true);
    root.querySelectorAll('button')[1].click();
    fixture.detectChanges();
    choose('Example Worker B');
    expect(names()).toEqual(['low', 'high']);
    expect(fixture.componentInstance.group()?.rows.every(row => row.providerId === 3)).toBe(true);
    expect(calls).toHaveLength(1);
  });

  it('shows default effort and cloud providers and selects a valid group after a range change', async () => {
    const cloud = { providerName: 'Example Cloud', local: false };
    const fixture = await render([row(cloud), row({ ...cloud, reasoningEffort: 'high' })]);
    const root: HTMLElement = fixture.nativeElement;
    expect(root.querySelector('.filter')?.textContent).toContain('Provider');
    expect(root.querySelector('.row-label')?.textContent).toContain('default');
    fixture.componentInstance.chosenGroup.set('provider:2');
    fixture.componentRef.setInput('end', '2026-10-20T00:00:00.000Z');
    fixture.detectChanges();
    expect(root.textContent).toContain('Loading request measurements');
    respond({ range: { start: '', end: '' }, rows: [row({ providerId: 4, reasoningEffort: 'medium' })] });
    await fixture.whenStable();
    fixture.detectChanges();
    expect(calls[1].end).toBe('2026-10-20T00:00:00.000Z');
    expect(root.querySelector('select')?.selectedOptions[0].text).toBe('medium');
    expect(root.querySelectorAll('.dot')).toHaveLength(6);
  });

  it('places real zeros at the origin and omits missing percentiles and groups without timing', async () => {
    const timeline = { ...row().timeline!, logosP50Ms: null, afterFirstP50Ms: 0, afterFirstP95Ms: 0 };
    const fixture = await render([
      row({ timeline }),
      row({ providerId: 3, providerName: 'Example Worker B', timeline: undefined }),
      row({ providerId: 4, providerName: 'Example Worker C', timeline: { ...timeline, samples: 0 } }),
    ]);
    const root: HTMLElement = fixture.nativeElement;
    const [logos, , tail] = root.querySelectorAll('.phase');
    expect(logos.querySelectorAll('.dot')).toHaveLength(1);
    expect(logos.querySelector('.plot')?.textContent).toContain('P50 —');
    expect(tail.querySelectorAll('.missing')).toHaveLength(2);
    const points = Array.from(tail.querySelectorAll<HTMLElement>('.point'));
    expect(points.map(point => point.style.getPropertyValue('--position'))).toEqual(['0%', '0%']);
    expect(points.map(point => point.textContent?.trim())).toEqual(['P50 0 ms', 'P95 0 ms']);
  });

  it('reloads when the scope changes', async () => {
    const fixture = create();
    respond({ range: { start: '', end: '' }, rows: [] });
    await fixture.whenStable();

    fixture.componentRef.setInput('scope', { ...SCOPE, teamId: 7 });
    fixture.detectChanges();

    expect(calls.length).toBe(2);
    expect(calls[1].scope.teamId).toBe(7);
  });

  it('reloads the same range when the refresh counter changes', async () => {
    const fixture = create();
    respond({ range: { start: '', end: '' }, rows: [] });
    await fixture.whenStable();

    fixture.componentRef.setInput('refresh', 1);
    fixture.detectChanges();

    expect(calls.length).toBe(2);
    expect(calls[1]).toEqual(calls[0]);
  });

  it('says so when nothing is in range or the load fails', async () => {
    const fixture = create();
    respond({ range: { start: '', end: '' }, rows: [] });
    await fixture.whenStable();
    fixture.detectChanges();
    expect(fixture.nativeElement.textContent).toContain(
      'No finished requests in the selected range.',
    );

    fixture.componentRef.setInput('end', '2026-10-19T13:00:00.000Z');
    fixture.detectChanges();
    reject(new Error('boom'));
    await fixture.whenStable();
    fixture.detectChanges();
    expect(fixture.nativeElement.textContent).toContain('Could not load request delays.');
  });
});
