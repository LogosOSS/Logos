import { SimpleChange } from '@angular/core';
import { vi } from 'vitest';
import { ComponentFixture, TestBed } from '@angular/core/testing';
import { providerLabel } from '../../statistics.utils';
import { RequestItem } from '../../statistics.models';
import { StatisticsService } from '../../services/statistics.service';
import { chaseStep, tokenLabel, RecentRequests } from './recent-requests';
import { StatsClockService } from '../../services/stats-clock.service';

describe('recent request time progression', () => {
  let fixture: ComponentFixture<RecentRequests>;
  const epoch = Date.parse('2026-11-13T12:00:00Z');
  const row = (changes: Partial<RequestItem> = {}): RequestItem => ({
    request_id: 'request-time', model_name: 'model', provider_name: 'provider', status: 'success',
    timestamp: new Date(epoch).toISOString(), enqueue_ts: new Date(epoch).toISOString(),
    scheduled_ts: new Date(epoch).toISOString(), request_complete_ts: null,
    ...changes,
  } as RequestItem);

  beforeEach(async () => {
    vi.useFakeTimers();
    vi.setSystemTime(epoch);
    await TestBed.configureTestingModule({
      imports: [RecentRequests], providers: [{ provide: StatisticsService, useValue: {} }],
    }).compileComponents();
    fixture = TestBed.createComponent(RecentRequests);
  });
  afterEach(() => {
    fixture?.destroy();
    vi.useRealTimers();
  });

  function push(item: RequestItem): void {
    fixture.componentRef.setInput('liveRequests', [item]);
    fixture.detectChanges();
  }

  it('shows a Benchmark badge only on requests the server marks as benchmarks', () => {
    push(row({ benchmark: true, scheduled_ts: null }));
    expect(fixture.nativeElement.querySelector('.rr-badge--benchmark')?.textContent).toBe('Benchmark');
    expect(fixture.nativeElement.querySelector('.rr-badge--queued')?.textContent).toBe('Queued');

    push(row({ benchmark: true, request_complete_ts: new Date(epoch).toISOString() }));
    expect(fixture.nativeElement.querySelector('.rr-badge--benchmark')?.textContent).toBe('Benchmark');

    push(row({ benchmark: false, environment: 'model-provider-benchmark' }));
    expect(fixture.nativeElement.querySelector('.rr-badge--benchmark')).toBeNull();
  });

  it('names the alias a request was sent to and nothing for a canonical-name request', () => {
    push(row({ model_name: 'example-large', requested_model: 'local-best' }));
    const alias = fixture.nativeElement.querySelector('.rr-card__alias');
    expect(alias?.textContent?.trim()).toBe('via local-best');
    expect(fixture.nativeElement.querySelector('.rr-card__model')?.textContent).toBe('example-large');

    push(row({ model_name: 'example-large', requested_model: null }));
    expect(fixture.nativeElement.querySelector('.rr-card__alias')).toBeNull();

    push(row({ model_name: 'example-large', requested_model: 'Example-Large' }));
    expect(fixture.nativeElement.querySelector('.rr-card__alias')).toBeNull();
  });

  it('shows canonical running and the provider even without a scheduling timestamp', () => {
    const running = row({ lifecycle_state: 'running', status: 'pending', scheduled_ts: null });
    push(running);
    expect(fixture.nativeElement.querySelector('.rr-badge--running')?.textContent).toBe('Running');
    expect(fixture.nativeElement.querySelector('.rr-badge--queued')).toBeNull();
    expect(fixture.componentInstance.providerLabelOf(running)).toBe('provider');
    expect(fixture.nativeElement.querySelector('.rr-card__elapsed')?.textContent?.trim()).toBe('—');
    push({ ...running, provider_call_ts: new Date(epoch - 1500).toISOString() });
    expect(fixture.nativeElement.querySelector('.rr-card__elapsed')?.textContent?.trim()).toBe('1.5s');
  });

  it('shows canonical errors and timeouts without timing data or stale live metrics', () => {
    const failed = row({
      lifecycle_state: 'error', status: 'error', scheduled_ts: null, total_seconds: null,
      error_message: 'Connection closed', streaming: true, tokens_per_second: 12,
    });
    push(failed);
    expect(fixture.nativeElement.querySelector('.rr-badge--error')?.textContent?.trim()).toBe('Error');
    expect(fixture.nativeElement.querySelector('.rr-card__error-message')).toBeNull();
    fixture.nativeElement.querySelector('.rr-card__error button').click();
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('.rr-card__error-message')?.textContent?.trim()).toBe('Connection closed');
    expect(fixture.nativeElement.querySelector('.rr-badge--hot')).toBeNull();
    expect(fixture.nativeElement.querySelector('.rr-badge--queued')).toBeNull();
    expect(fixture.nativeElement.querySelector('.rr-card__rate')).toBeNull();
    expect(fixture.nativeElement.querySelector('.rr-card__total-time')?.textContent?.trim()).toBe('—');

    push({ ...failed, status: 'timeout', error_message: 'Deadline exceeded' });
    expect(fixture.nativeElement.querySelector('.rr-badge--timeout')?.textContent?.trim()).toBe('Timeout');
    expect(fixture.nativeElement.querySelector('.rr-card__error-message')?.textContent?.trim()).toBe('Deadline exceeded');
  });

  it('keeps Hot and Cold for successful requests with canonical finished state', () => {
    const finished = row({ lifecycle_state: 'finished', status: 'success', scheduled_ts: null });
    push({ ...finished, cold_start: false });
    expect(fixture.nativeElement.querySelector('.rr-badge--hot')?.textContent?.trim()).toBe('Hot');
    push({ ...finished, cold_start: true });
    expect(fixture.nativeElement.querySelector('.rr-badge--cold')?.textContent?.trim()).toBe('Cold');
    expect(fixture.nativeElement.querySelector('.rr-badge--queued')).toBeNull();
  });

  it('refreshes the clock before rendering a newly scheduled row between ticks', () => {
    push(row({ scheduled_ts: null }));
    vi.advanceTimersByTime(500);
    const running = row({ scheduled_ts: new Date(epoch + 400).toISOString() });
    push(running);
    expect(fixture.componentInstance.elapsedOf(running)).toBe('0.1s');
  });

  it('keeps a steady ticker when streaming pushes arrive faster than its cadence', () => {
    const running = row();
    push(running);
    for (let i = 0; i < 9; i++) {
      vi.advanceTimersByTime(100);
      push({ ...running, completion_tokens: i });
    }
    vi.advanceTimersByTime(100);
    expect(fixture.componentInstance.elapsedOf(running)).toBe('1.0s');
    vi.advanceTimersByTime(1000);
    expect(fixture.componentInstance.elapsedOf(running)).toBe('2.0s');
  });

  it('advances relative ages every second without another push, including completed rows', () => {
    const complete = row({ request_complete_ts: new Date(epoch).toISOString(), total_seconds: 0.5 });
    push(complete);
    vi.advanceTimersByTime(10_000);
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('.rr-card__age').textContent.trim()).toBe('10s ago');
    vi.advanceTimersByTime(1000);
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('.rr-card__age').textContent.trim()).toBe('11s ago');
    expect(fixture.componentInstance.totalTimeLabelOf(complete)).toBe('0.50s');
  });

  it('uses the server clock when the browser is behind and advances queue time between pushes', () => {
    vi.setSystemTime(epoch - 300_000);
    TestBed.inject(StatsClockService).synchronize(new Date(epoch + 100).toISOString());
    const queued = row({ scheduled_ts: null });
    push(queued);
    expect(fixture.componentInstance.totalTimeLabelOf(queued)).toBe('0.1s');
    vi.advanceTimersByTime(2000);
    expect(fixture.componentInstance.totalTimeLabelOf(queued)).toBe('2.1s');
  });

  it('bounds cross-host timestamp skew and old negative stored durations at zero', () => {
    const future = row({ scheduled_ts: new Date(epoch + 500).toISOString() });
    push(future);
    expect(fixture.componentInstance.elapsedOf(future)).toBe('0.0s');
    push(row({ request_complete_ts: new Date(epoch).toISOString(), total_seconds: -1,
      queue_seconds: -2, duration: -0.5 }));
    expect(fixture.nativeElement.textContent).toContain('queue 0.00s · exec 0.00s');
    expect(fixture.nativeElement.querySelector('.rr-card__total-time').textContent.trim()).toBe('0.00s');
  });
});

/**
 * The provider label of a request row.
 *
 * The log row carries a provider from the moment it is enqueued — the
 * deployment the request was made for, not the one that will serve it. While
 * the request is still queued at the orchestrator nothing has been forwarded
 * anywhere, so naming a provider would show a decision that has not been made
 * yet, and a row whose provider changes at the end must be able to grow into
 * the real one rather than keeping the early guess.
 */
describe('providerLabel', () => {
  it('says none while the request is still queued, even though a provider is on the row', () => {
    // The enqueue-time write already recorded the deployment the request was
    // made for — the very figure the row must not show before forwarding.
    expect(
      providerLabel({
        provider_name: 'gpu-01',
        scheduled_ts: null,
        request_complete_ts: null,
      }),
    ).toBe('none');
  });

  it('shows the provider once the request has been forwarded', () => {
    expect(
      providerLabel({
        provider_name: 'gpu-02',
        scheduled_ts: '2026-08-28T10:15:30Z',
        request_complete_ts: null,
      }),
    ).toBe('gpu-02');
  });

  it('shows the provider of a settled row', () => {
    expect(
      providerLabel({
        provider_name: 'azure-openai',
        scheduled_ts: '2026-08-28T10:15:30Z',
        request_complete_ts: '2026-08-28T10:15:42Z',
      }),
    ).toBe('azure-openai');
  });

  it('falls back to none for a settled row without a provider of its own', () => {
    // A request that failed before anything was scheduled has a terminal
    // state but never a forwarding — its row has no provider to name.
    expect(
      providerLabel({
        provider_name: null,
        scheduled_ts: null,
        request_complete_ts: '2026-08-28T10:15:42Z',
      }),
    ).toBe('none');
    expect(
      providerLabel({
        provider_name: '',
        scheduled_ts: '2026-08-28T10:15:30Z',
        request_complete_ts: null,
      }),
    ).toBe('none');
  });
});

/**
 * The count-up behind the live token line.
 *
 * A push lands a new target; between pushes the figure on screen moves part of
 * the way there every frame, so a jump of nine tokens reads as motion instead
 * of a teleport.
 */
describe('chaseStep', () => {
  it('stays put when the target has not moved', () => {
    expect(chaseStep(42, 42)).toBe(42);
  });

  it('closes 30% of the gap per frame, at least one token', () => {
    expect(chaseStep(0, 10)).toBe(3);
    expect(chaseStep(3, 10)).toBe(6);
    expect(chaseStep(6, 10)).toBe(8);
    expect(chaseStep(8, 10)).toBe(9);
  });

  it('reaches the target in the frame that would overshoot it', () => {
    expect(chaseStep(9, 10)).toBe(10);
    expect(chaseStep(0, 1)).toBe(1);
  });

  it('runs a long queue of growth out in a handful of frames', () => {
    // 1200 tokens: the first frame already takes a third of the way.
    let n = 0;
    for (let i = 0; i < 50 && n < 1200; i++) n = chaseStep(n, 1200);
    expect(n).toBe(1200);
  });

  it('snaps to a lower target instead of counting backwards', () => {
    // The estimate the real prompt replaced: 1200 down to 1187. A backwards
    // count-up would read as the number falling out of the air.
    expect(chaseStep(1200, 1187)).toBe(1187);
  });
});

describe('tokenLabel', () => {
  const shown = { p: 1200, c: 42 };

  it('shows nothing when neither figure is known', () => {
    expect(tokenLabel(null, null, shown, false)).toBeNull();
  });

  it('shows the figures the row is displaying, padded with zero', () => {
    expect(tokenLabel(1200, 42, shown, false)).toBe('↑1200 ↓42');
    expect(tokenLabel(null, 42, { p: 0, c: 42 }, false)).toBe('↑0 ↓42');
  });

  it('marks a prompt the upstream has not stated yet', () => {
    // The request still queues; 1200 is what the body looks like in tokens,
    // not what a model counted. The tilde keeps the page honest about that.
    expect(tokenLabel(1200, 0, { p: 1200, c: 0 }, true)).toBe('↑~1200 ↓0');
    expect(tokenLabel(1200, 0, { p: 1200, c: 0 }, false)).toBe('↑1200 ↓0');
  });
});

describe('server-supplied feed count', () => {
  const settledRow: RequestItem = {
    request_id: 'req-feed-total',
    model_name: 'model-a',
    provider_name: 'gpu-01',
    is_cloud: false,
    status: 'success',
    timestamp: '2026-08-29T10:00:00Z',
    duration: 12,
    cold_start: false,
    enqueue_ts: '2026-08-29T10:00:00Z',
    scheduled_ts: '2026-08-29T10:00:01Z',
    request_complete_ts: '2026-08-29T10:00:13Z',
    queue_seconds: 1,
    total_seconds: 13,
    initial_priority: 'normal',
    priority_when_scheduled: 'normal',
    queue_depth_at_enqueue: 0,
    error_message: null,
    team_name: 'Team 1',
    username: 'operator',
    full_name: 'The Operator',
    api_key_name: 'dev key',
    api_key_type: 'developer',
    environment: null,
    prompt_tokens: 1200,
    completion_tokens: 42,
    total_tokens: 1242,
    cost_microcents: 123,
  };

  let component: RecentRequests;

  async function createComponent(totalInRange: number | null): Promise<RecentRequests> {
    await TestBed.configureTestingModule({
      imports: [RecentRequests],
      providers: [{ provide: StatisticsService, useValue: {} }],
    }).compileComponents();
    const fixture: ComponentFixture<RecentRequests> = TestBed.createComponent(RecentRequests);
    component = fixture.componentInstance;
    component.totalInRange = totalInRange;
    component.liveRequests = [settledRow];
    component.ngOnChanges({
      totalInRange: new SimpleChange(0, totalInRange, true),
      liveRequests: new SimpleChange([], [settledRow], true),
    });
    fixture.detectChanges();
    return component;
  }

  afterEach(() => {
    // The toolbar runs its own ticker and the token line its own chase; drop
    // both so no test keeps a timer alive past the one that started it.
    component.ngOnDestroy();
  });

  it('has no figure at all, so the header can show "—" instead of a wrong one', async () => {
    expect((await createComponent(null)).totalCount()).toBeNull();
  });

  it('shows the feed total once the first push for it lands', async () => {
    expect((await createComponent(7)).totalCount()).toBe(7);
  });

  it('does not offer a next page when the exact count fills one page', async () => {
    const feed = await createComponent(10);
    const rows = Array.from({ length: 10 }, (_, index) => ({
      ...settledRow, request_id: `req-${index}`,
    }));
    feed.liveRequests = rows;
    feed.ngOnChanges({ liveRequests: new SimpleChange([settledRow], rows, false) });
    expect(feed.hasNext()).toBe(false);

    feed.totalInRange = 11;
    feed.ngOnChanges({ totalInRange: new SimpleChange(10, 11, false) });
    expect(feed.hasNext()).toBe(true);
  });
});

/**
 * Caller chips on a recent-request row.
 *
 * Developer keys already name the person; the key name repeats them and is
 * dropped. Application keys are team credentials — show the environment with
 * the key icon instead of a user chip.
 */
describe('caller chips', () => {
  const base: RequestItem = {
    request_id: 'req-caller',
    model_name: 'model-a',
    provider_name: 'gpu-01',
    is_cloud: false,
    status: 'success',
    timestamp: '2026-08-29T10:00:00Z',
    duration: 1,
    cold_start: false,
    enqueue_ts: '2026-08-29T10:00:00Z',
    scheduled_ts: '2026-08-29T10:00:01Z',
    request_complete_ts: '2026-08-29T10:00:02Z',
    queue_seconds: 0,
    total_seconds: 1,
    initial_priority: null,
    priority_when_scheduled: null,
    queue_depth_at_enqueue: null,
    error_message: null,
    team_name: 'Logos',
    username: 'tobias.wasner',
    full_name: 'Tobias Wasner',
    api_key_name: 'tobias.wasner-Logos-key',
    api_key_type: 'developer',
    environment: null,
    prompt_tokens: null,
    completion_tokens: null,
    total_tokens: null,
    cost_microcents: null,
  };

  let component: RecentRequests;

  beforeEach(async () => {
    await TestBed.configureTestingModule({
      imports: [RecentRequests],
      providers: [{ provide: StatisticsService, useValue: {} }],
    }).compileComponents();
    const fixture = TestBed.createComponent(RecentRequests);
    component = fixture.componentInstance;
  });

  afterEach(() => {
    component.ngOnDestroy();
  });

  it('hides the key chip for developer keys so the user is not repeated', () => {
    expect(component.showRequester(base)).toBe(true);
    expect(component.keyChipOf(base)).toBe('');
  });

  it('shows the environment with the key chip for application keys', () => {
    const app: RequestItem = {
      ...base,
      api_key_type: 'application',
      api_key_name: 'docs-role-logos-app-key',
      username: null,
      full_name: null,
      environment: 'production',
    };
    expect(component.showRequester(app)).toBe(false);
    expect(component.keyChipOf(app)).toBe('production');
  });

  it('drops the "-" environment placeholder and falls back to the key name', () => {
    const app: RequestItem = {
      ...base,
      api_key_type: 'application',
      api_key_name: 'docs-role-logos-app-key',
      username: null,
      full_name: null,
      environment: '-',
    };
    expect(component.environmentOf(app)).toBe('');
    expect(component.keyChipOf(app)).toBe('docs-role-logos-app-key');
  });
});

describe('model selection across request pages', () => {
  let fixture: ComponentFixture<RecentRequests>;
  afterEach(() => fixture?.destroy());

  it('passes the model selection to older pages and discards an in-flight page when it changes', async () => {
    let resolvePage!: (value: import('../../services/statistics.service').LatestRequestsPage) => void;
    const calls: unknown[][] = [];
    const getLatestRequests = (...args: unknown[]) => {
      calls.push(args);
      return new Promise<import('../../services/statistics.service').LatestRequestsPage>(resolve => resolvePage = resolve);
    };
    await TestBed.configureTestingModule({
      imports: [RecentRequests], providers: [{ provide: StatisticsService, useValue: { getLatestRequests } }],
    }).compileComponents();
    fixture = TestBed.createComponent(RecentRequests);
    const rows = Array.from({ length: 10 }, (_, index) => ({
      request_id: `request-${index}`, model_name: 'model', provider_name: 'worker',
      status: 'success', timestamp: '2026-09-01T12:00:00Z', enqueue_ts: '2026-09-01T12:00:00Z',
      scheduled_ts: '2026-09-01T12:00:01Z', request_complete_ts: '2026-09-01T12:00:02Z',
    } as RequestItem));
    fixture.componentRef.setInput('liveRequests', rows);
    fixture.componentRef.setInput('range', { startIso: '2026-09-01T00:00:00Z', endIso: '2026-09-02T00:00:00Z' });
    fixture.componentRef.setInput('filterModelIds', ['1', '2']);
    fixture.detectChanges();
    const next = fixture.componentInstance.nextPage();
    expect(calls[0][3]).toMatchObject({ modelIds: [1, 2] });
    // The page's provider selection arrives as ids and narrows the feed pages.
    expect(calls[0][3]).toHaveProperty('providerIds', []);
    fixture.componentRef.setInput('filterModelIds', ['2']);
    fixture.detectChanges();
    resolvePage({ requests: [rows[0]], total: 11, limit: 10, has_more: false, next_cursor: null });
    await next;
    expect(fixture.componentInstance.pageIndex()).toBe(0);
    expect(fixture.componentInstance.displayItems()).toEqual(rows);
    expect(fixture.componentInstance.loading()).toBe(false);
    expect(fixture.componentInstance.filterActive()).toBe(true);
  });
});
