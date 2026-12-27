import { TestBed } from '@angular/core/testing';
import { provideHttpClient } from '@angular/common/http';
import { HttpTestingController, provideHttpClientTesting } from '@angular/common/http/testing';

import { AuthService } from '../auth/services/auth.service';
import {
  AppNotification,
  NotificationService,
  buildNotificationWsUrl,
  notificationMeta,
} from './notification.service';

/**
 * The inbox calls and the shared unread count the bell's badge reads. The
 * live socket is not opened here (`start()` is not called).
 */

const item = (overrides: Partial<AppNotification> = {}): AppNotification => ({
  id: 7,
  type: 'budget_hit',
  title: 'Budget hit',
  body: null,
  payload: null,
  source: 'webservice',
  actor_user_id: null,
  created_at: '2026-10-14T10:00:00Z',
  read: false,
  ...overrides,
});

describe('NotificationService', () => {
  let service: NotificationService;
  let http: HttpTestingController;

  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [
        provideHttpClient(),
        provideHttpClientTesting(),
        { provide: AuthService, useValue: { freshToken: vi.fn().mockResolvedValue('t') } },
      ],
    });
    service = TestBed.inject(NotificationService);
    http = TestBed.inject(HttpTestingController);
  });

  afterEach(() => http.verify());

  it('lists the inbox with filter and paging parameters', async () => {
    const pending = service.list({ unreadOnly: true, page: 2, size: 15 });
    const req = http.expectOne((r) => r.url === '/api/me/notifications');
    expect(req.request.params.get('unreadOnly')).toBe('true');
    expect(req.request.params.get('page')).toBe('2');
    expect(req.request.params.get('size')).toBe('15');
    req.flush({ content: [item()], total_elements: 1, total_pages: 1, number: 2, last: true });
    expect((await pending).content[0].id).toBe(7);
  });

  it('reads the unread count into the shared signal', async () => {
    const pending = service.refreshUnreadCount();
    http.expectOne('/api/me/notifications/unread-count').flush(4);
    await pending;
    expect(service.unreadCount()).toBe(4);
  });

  const COUNT_URL = '/api/me/notifications/unread-count';

  it('marks one item read, lowers the count, then confirms it from the server', async () => {
    service.unreadCount.set(2);
    const unread = item();
    const pending = service.markRead(unread);
    http.expectOne({ method: 'POST', url: '/api/me/notifications/7/read' }).flush(null);
    await pending;
    expect(unread.read).toBe(true);
    expect(service.unreadCount()).toBe(1);
    http.expectOne(COUNT_URL).flush(1);
  });

  it('sends one request for two clicks on the same unread item', async () => {
    service.unreadCount.set(2);
    const unread = item();
    const first = service.markRead(unread);
    const second = service.markRead(unread);
    http.expectOne({ method: 'POST', url: '/api/me/notifications/7/read' }).flush(null);
    await Promise.all([first, second]);
    expect(service.unreadCount()).toBe(1);
    http.expectOne(COUNT_URL).flush(1);
  });

  it('ignores a count response that a later change already superseded', async () => {
    // The reconnect read starts, computed before the push arrives.
    const reconnect = service.refreshUnreadCount();
    const stale = http.expectOne(COUNT_URL);
    // A push arrives: badge +1 and a newer confirmation read.
    (service as unknown as { adjustUnreadCount(f: (n: number) => number): void }).adjustUnreadCount((n) => n + 1);
    const fresh = http.match(COUNT_URL).find((r) => r !== stale)!;
    fresh.flush(1);
    stale.flush(0);
    await reconnect;
    await Promise.resolve();
    expect(service.unreadCount()).toBe(1);
  });

  it('does not call the server for an item that is already read', async () => {
    await service.markRead(item({ read: true }));
    http.expectNone('/api/me/notifications/7/read');
  });

  it('marks everything read, then takes the server count (an item published meanwhile)', async () => {
    service.unreadCount.set(5);
    const pending = service.markAllRead();
    http.expectOne({ method: 'POST', url: '/api/me/notifications/read-all' }).flush(null);
    await pending;
    expect(service.unreadCount()).toBe(0);
    http.expectOne(COUNT_URL).flush(1);
    await Promise.resolve();
    expect(service.unreadCount()).toBe(1);
  });

  it('builds the socket URL on the page origin and encodes the token', () => {
    expect(buildNotificationWsUrl('a b')).toMatch(/^wss?:\/\/[^/]+\/api\/ws\/notifications\?token=a%20b$/);
  });

  it('draws a failed deployment as an error and a finished one as a success', () => {
    expect(notificationMeta('deployment').tone).toBe('success');
    expect(notificationMeta('deployment_failed')).toEqual({
      label: 'Deployment failed',
      icon: 'pi-exclamation-triangle',
      tone: 'error',
    });
  });

  it('distinguishes an estimated cloud charge from usage that still has no price', () => {
    expect(notificationMeta('cloud_billing_fallback')).toEqual({
      label: 'Fallback estimate', icon: 'pi-calculator', tone: 'warning',
    });
    expect(notificationMeta('cloud_billing_unknown')).toEqual({
      label: 'Unpriced usage', icon: 'pi-question-circle', tone: 'error',
    });
  });

  it('draws the remote-code approval as a warning that needs attention', () => {
    expect(notificationMeta('trust_remote_code_required')).toEqual({
      label: 'Approval needed', icon: 'pi-shield', tone: 'warning',
    });
  });

  it('draws the newer commit of an approved model as an ordinary notice', () => {
    expect(notificationMeta('trust_remote_code_update')).toEqual({
      label: 'Newer commit', icon: 'pi-sync', tone: 'primary',
    });
  });

  it('falls back to a generic look for types it does not know', () => {
    expect(notificationMeta('budget_hit').icon).toBe('pi-wallet');
    expect(notificationMeta('something_new')).toEqual({ label: 'Notification', icon: 'pi-bell', tone: 'primary' });
  });
});


describe('notification cross-tab badge sync', () => {
  /**
   * Marking notifications read happens in one browser tab while the socket
   * only carries new arrivals, so sibling tabs learn of the change through a
   * BroadcastChannel and re-read the server count. Issue #413.
   */
  const COUNT_URL = '/api/me/notifications/unread-count';

  class Channel {
    static instances: Channel[] = [];
    onmessage: ((event: MessageEvent) => void) | null = null;
    readonly posted: unknown[] = [];
    closed = false;
    constructor(readonly name: string) { Channel.instances.push(this); }
    postMessage(message: unknown): void { this.posted.push(message); }
    close(): void { this.closed = true; }
  }
  class Socket {
    static instances: Socket[] = [];
    close = vi.fn();
    constructor(readonly url: string) { Socket.instances.push(this); }
  }

  let service: NotificationService;
  let http: HttpTestingController;

  beforeEach(() => {
    Channel.instances = [];
    Socket.instances = [];
    vi.stubGlobal('BroadcastChannel', Channel);
    vi.stubGlobal('WebSocket', Socket);
    TestBed.configureTestingModule({
      providers: [
        provideHttpClient(), provideHttpClientTesting(),
        { provide: AuthService, useValue: { freshToken: vi.fn().mockResolvedValue('t') } },
      ],
    });
    service = TestBed.inject(NotificationService);
    http = TestBed.inject(HttpTestingController);
  });

  afterEach(() => {
    service.stop();
    http.verify();
    vi.unstubAllGlobals();
  });

  it('opens the sync channel on start and closes it on stop', () => {
    service.start();
    http.expectOne(COUNT_URL).flush(3);
    expect(Channel.instances.map((c) => c.name)).toEqual(['logos-notifications-reads']);
    service.stop();
    expect(Channel.instances[0].closed).toBe(true);
  });

  it('tells sibling tabs when this tab marks one item read', async () => {
    service.start();
    http.expectOne(COUNT_URL).flush(2);
    const channel = Channel.instances[0];
    const pending = service.markRead(item());
    http.expectOne({ method: 'POST', url: '/api/me/notifications/7/read' }).flush(null);
    await pending;
    http.expectOne(COUNT_URL).flush(1);
    expect(channel.posted).toEqual(['read-changed']);
  });

  it('tells sibling tabs when this tab marks everything read', async () => {
    service.start();
    http.expectOne(COUNT_URL).flush(2);
    const channel = Channel.instances[0];
    const pending = service.markAllRead();
    http.expectOne({ method: 'POST', url: '/api/me/notifications/read-all' }).flush(null);
    await pending;
    http.expectOne(COUNT_URL).flush(0);
    expect(channel.posted).toEqual(['read-changed']);
  });

  it('re-reads the badge count when a sibling tab reports a read change', async () => {
    service.start();
    http.expectOne(COUNT_URL).flush(3);
    service.unreadCount.set(3);
    Channel.instances[0].onmessage!({ data: 'read-changed' } as MessageEvent);
    http.expectOne(COUNT_URL).flush(0);
    await Promise.resolve();
    expect(service.unreadCount()).toBe(0);
  });

  it('leaves the badge alone when the channel message fails to reach the server', async () => {
    service.start();
    http.expectOne(COUNT_URL).flush(3);
    service.unreadCount.set(3);
    Channel.instances[0].onmessage!({ data: 'read-changed' } as MessageEvent);
    http.expectOne(COUNT_URL).error(new ErrorEvent('offline'));
    await Promise.resolve();
    expect(service.unreadCount()).toBe(3);
  });
});

describe('notification websocket token refresh', () => {
  class Socket {
    static instances: Socket[] = [];
    onclose: ((event: CloseEvent) => void) | null = null;
    close = vi.fn();
    constructor(readonly url: string) { Socket.instances.push(this); }
  }
  let service: NotificationService;
  let freshToken: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    vi.useFakeTimers();
    Socket.instances = [];
    vi.stubGlobal('WebSocket', Socket);
    freshToken = vi.fn().mockResolvedValueOnce('old-token')
      .mockResolvedValueOnce('').mockResolvedValueOnce('fresh-token');
    TestBed.configureTestingModule({
      providers: [
        provideHttpClient(), provideHttpClientTesting(),
        { provide: AuthService, useValue: { freshToken } },
      ],
    });
    service = TestBed.inject(NotificationService);
    vi.spyOn(service, 'refreshUnreadCount').mockResolvedValue();
  });

  afterEach(() => {
    service.stop();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it('forces a fresh token after expiry and keeps retrying refresh if it fails', async () => {
    service.start();
    await Promise.resolve();
    expect(Socket.instances[0].url).toContain('token=old-token');
    Socket.instances[0].onclose!({ code: 4001 } as CloseEvent);
    await vi.advanceTimersByTimeAsync(2000);
    expect(freshToken).toHaveBeenLastCalledWith(true);
    expect(Socket.instances).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(4000);
    expect(freshToken).toHaveBeenLastCalledWith(true);
    expect(Socket.instances).toHaveLength(2);
    expect(Socket.instances[1].url).toContain('token=fresh-token');
  });
});
