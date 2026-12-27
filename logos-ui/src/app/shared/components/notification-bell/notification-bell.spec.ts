import { signal } from '@angular/core';
import { ComponentFixture, TestBed } from '@angular/core/testing';

import { AppNotification, NotificationService } from '../../../core/services/notification.service';
import { NotificationBell } from './notification-bell';
import { provideRouter, Router } from '@angular/router';

/**
 * The popover's behaviour against a fake service: opening loads the first
 * page, the filter reloads, clicking an item marks it read, scrolling to the
 * end fetches older items, and a pushed item appears at the top.
 */

const item = (id: number, read = false): AppNotification => ({
  id,
  type: 'batch_job_finished',
  title: `Item ${id}`,
  body: null,
  payload: null,
  source: 'webservice',
  actor_user_id: null,
  created_at: '2026-10-14T10:00:00Z',
  read,
});

class FakeNotificationService {
  unreadCount = signal(2);
  latest = signal<AppNotification | null>(null);
  start = vi.fn();
  stop = vi.fn();
  list = vi.fn();
  markRead = vi.fn().mockImplementation(async (n: AppNotification) => {
    n.read = true;
    this.unreadCount.update((c) => c - 1);
  });
  markAllRead = vi.fn().mockImplementation(async () => this.unreadCount.set(0));
}

describe('NotificationBell', () => {
  let fixture: ComponentFixture<NotificationBell>;
  let bell: NotificationBell;
  let service: FakeNotificationService;

  beforeEach(async () => {
    service = new FakeNotificationService();
    service.list.mockResolvedValue({ content: [item(2), item(1, true)], total_elements: 2, total_pages: 1, number: 0, last: true });
    await TestBed.configureTestingModule({
      imports: [NotificationBell],
      providers: [provideRouter([]), { provide: NotificationService, useValue: service }],
    }).compileComponents();
    fixture = TestBed.createComponent(NotificationBell);
    bell = fixture.componentInstance;
    fixture.detectChanges();
  });

  it('starts the live connection with the shell and stops it with it', () => {
    expect(service.start).toHaveBeenCalled();
    fixture.destroy();
    expect(service.stop).toHaveBeenCalled();
  });

  it('shows the unread count on the badge, capped at 99+', () => {
    expect(fixture.nativeElement.querySelector('.bell__badge').textContent.trim()).toBe('2');
    service.unreadCount.set(140);
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('.bell__badge').textContent.trim()).toBe('99+');
  });

  it('loads the first page when opened', async () => {
    await bell.toggle();
    fixture.detectChanges();
    expect(service.list).toHaveBeenCalledWith({ unreadOnly: false, page: 0, size: 15 });
    expect(fixture.nativeElement.querySelectorAll('.item').length).toBe(2);
    expect(fixture.nativeElement.querySelectorAll('.item--unread').length).toBe(1);
  });

  it('reloads with the unread filter', async () => {
    await bell.toggle();
    await bell.setFilter(true);
    expect(service.list).toHaveBeenLastCalledWith({ unreadOnly: true, page: 0, size: 15 });
  });

  it('marks a clicked item read', async () => {
    await bell.toggle();
    await bell.markRead(bell.items()[0]);
    expect(service.markRead).toHaveBeenCalled();
    expect(bell.items()[0].read).toBe(true);
  });

  for (const selector of ['strong.item__title', '.item__body', '.item__meta', '.item__icon']) {
    it(`only marks the card read when ${selector} is clicked, and opens no dialog`, async () => {
      service.list.mockResolvedValue({ content: [{ ...item(1), body: 'Job completed' }], last: true });
      await bell.toggle();
      fixture.detectChanges();
      const card: HTMLButtonElement = fixture.nativeElement.querySelector('.item__read');
      expect(card.getAttribute('aria-haspopup')).toBeNull();
      card.querySelector<HTMLElement>(selector)!.click();
      await fixture.whenStable();
      expect(service.markRead).toHaveBeenCalledTimes(1);
      expect(document.querySelector('[aria-modal=true]')).toBeNull();
      expect(bell.open()).toBe(true);
    });
  }

  it('opens the full message and marks the card read from the arrow', async () => {
    service.list.mockResolvedValue({ content: [{ ...item(1), body: 'Job completed' }], last: true });
    await bell.toggle();
    fixture.detectChanges();
    const more: HTMLButtonElement = fixture.nativeElement.querySelector('.item__more');
    expect(more.getAttribute('aria-haspopup')).toBe('dialog');
    more.click();
    await fixture.whenStable();
    expect(service.markRead).toHaveBeenCalledTimes(1);
    expect(document.querySelector('[aria-modal=true] .detail__body')?.textContent).toBe('Job completed');
    expect(bell.open()).toBe(true);
  });

  describe('deployment notifications', () => {
    const planId = '6f1c1d2e-3b4a-4c5d-8e9f-0a1b2c3d4e5f';
    const newDeployment = (): AppNotification => ({ ...item(5), type: 'deployment', title: 'Deployment #12 succeeded',
      body: 'Now runs a new version · 4/4 deployers updated', payload: { plan_id: planId, number: 12 } });

    it('marks the card read on a click and opens the full message only from the arrow', async () => {
      service.list.mockResolvedValue({ content: [newDeployment()], last: true });
      await bell.toggle();
      fixture.detectChanges();
      const card: HTMLButtonElement = fixture.nativeElement.querySelector('.item__read');
      card.querySelector<HTMLElement>('.item__body')!.click();
      await fixture.whenStable();
      expect(service.markRead).toHaveBeenCalledOnce();
      expect(document.querySelector('[aria-modal=true]')).toBeNull();

      fixture.nativeElement.querySelector('.item__more').click();
      await fixture.whenStable();
      expect(document.querySelector('[aria-modal=true] .detail__body')?.textContent).toContain('4/4 deployers updated');
      expect(bell.open()).toBe(true);
    });

    it('links to the deployment page and marks the card read when the link is followed', async () => {
      const navigate = vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
      service.list.mockResolvedValue({ content: [newDeployment()], last: true });
      await bell.toggle();
      fixture.detectChanges();
      const link: HTMLAnchorElement = fixture.nativeElement.querySelector('.item__link');
      expect(link.textContent!.trim()).toBe('View details');
      expect(link.getAttribute('href')).toBe(`/deployments/${planId}`);
      link.click();
      expect(navigate.mock.calls[0][0].toString()).toBe(`/deployments/${planId}`);
      expect(service.markRead).toHaveBeenCalledOnce();
      expect(bell.open()).toBe(false);
    });
  });

  const gated = (payload: unknown): AppNotification => ({
    ...item(7),
    type: 'gated_model_requested',
    title: 'Gated model requested',
    body: 'Gated model meta-llama/llama-3.1-8b has been requested.',
    payload,
  });

  it('links a gated-model notification to the model in a new tab', async () => {
    service.list.mockResolvedValue({
      content: [gated({ model: 'meta-llama/llama-3.1-8b' })],
      total_elements: 1, total_pages: 1, number: 0, last: true,
    });
    await bell.toggle();
    fixture.detectChanges();
    const link: HTMLAnchorElement = fixture.nativeElement.querySelector('a.item__link');
    expect(link.href).toBe('https://huggingface.co/meta-llama/llama-3.1-8b');
    expect(link.target).toBe('_blank');
    expect(link.relList.contains('noopener')).toBe(true);
    link.addEventListener('click', (event) => event.preventDefault(), { once: true });
    link.click();
    expect(bell.items()[0].read).toBe(true);
    expect(bell.open()).toBe(true);
  });

  it('keeps click-to-read for a notification without a valid destination', async () => {
    service.list.mockResolvedValue({
      content: [gated({ model: 'https://huggingface.co/evil/x' })],
      total_elements: 1, total_pages: 1, number: 0, last: true,
    });
    await bell.toggle();
    fixture.detectChanges();
    expect(fixture.nativeElement.querySelector('a.item__link')).toBeNull();
    fixture.nativeElement.querySelector('button.item__read').click();
    expect(bell.items()[0].read).toBe(true);
  });

  it.each(['cloud_billing_unknown', 'cloud_billing_fallback'])('marks %s read through its visible prices link', async type => {
    vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
    service.list.mockResolvedValue({ content: [{ ...item(9), type, payload: { model_id: 7 } }], last: true });
    await bell.toggle();
    fixture.detectChanges();
    const card = fixture.nativeElement.querySelector('.item--billing');
    expect(card.querySelector('strong.item__title')).toBeTruthy();
    const link = card.querySelector('a');
    expect(link.textContent.trim()).toBe('View prices');
    expect(link.getAttribute('href')).toBe('/models/7/details?tab=prices');
    link.click();
    await fixture.whenStable();
    expect(service.markRead).toHaveBeenCalledOnce();
  });

  for (const read of [false, true]) {
    it(`opens the exact benchmark and closes the panel for a ${read ? 'read' : 'new'} notification`, async () => {
      const navigate = vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
      const notification = { ...item(9, read), type: 'benchmark_result_ready',
        body: 'Worker restored.\nLast interruption: GPU capacity was unavailable during restoration.',
        payload: { model_id: 1, benchmark_id: 115, best_benchmark_id: 99 } };
      service.list.mockResolvedValue({ content: [notification], last: true });
      await bell.toggle();
      fixture.detectChanges();
      const link: HTMLAnchorElement = fixture.nativeElement.querySelector('.item__link');
      expect(link.getAttribute('href')).toBe('/models/1/details?tab=performance&benchmark=115');
      link.click();
      expect(navigate.mock.calls[0][0].toString()).toBe('/models/1/details?tab=performance&benchmark=115');
      expect(bell.open()).toBe(false);
      expect(bell.detail()).toBeNull();
      expect(service.markRead).toHaveBeenCalledTimes(read ? 0 : 1);
    });
  }

  it('opens the original long title and complete historical message, then returns focus to the arrow on Escape', async () => {
    const originalTitle = 'Results of the automatic performance benchmark for a long model and worker name';
    const reason = 'A request was still running when the maintenance window ended.';
    service.list.mockResolvedValue({ content: [{
      ...item(9, true), type: 'benchmark_result_ready', title: originalTitle,
      body: 'Status: interrupted_recovered.\n' + reason + '\nBenchmark #115. Median 52916 → 64876 ms, p95 1000 → 1001 ms (baseline → result).',
      payload: { status: 'interrupted_recovered', provider_name: 'Worker A', model_id: 1, benchmark_id: 115 },
    }], last: true });
    await bell.toggle();
    fixture.detectChanges();
    const card: HTMLButtonElement = fixture.nativeElement.querySelector('.item__read');
    expect(card.querySelector('.item__title')?.textContent).not.toBe(originalTitle);
    expect(card.querySelector('.item__body')?.textContent).not.toContain(reason);
    const more: HTMLButtonElement = fixture.nativeElement.querySelector('.item__more');
    more.focus();
    more.click();
    await fixture.whenStable();
    const dialog = document.querySelector<HTMLElement>('[role=dialog][aria-modal=true]')!;
    const heading = dialog.querySelector('h2')!;
    expect(heading.textContent).toBe(originalTitle);
    expect(dialog.getAttribute('aria-label')).toBe(originalTitle);
    expect(dialog.querySelector('.detail__body')?.textContent).toBe('Benchmark interrupted; worker configuration recovered.\n' + reason
      + '\nBenchmark #115. Median 52.9 s → 64.9 s, p95 1 s → 1.001 s (baseline → result).');
    expect(dialog.querySelector('a')?.getAttribute('href')).toBe('/models/1/details?tab=performance&benchmark=115');
    // The overlay lives outside the bell. Reading its body must leave the inbox open.
    heading.click();
    expect(bell.open()).toBe(true);
    heading.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await fixture.whenStable();
    expect(document.querySelector('[aria-modal=true]')).toBeNull();
    expect(bell.open()).toBe(true);
    expect(document.activeElement).toBe(more);
    more.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    await fixture.whenStable();
    expect(bell.open()).toBe(false);
    expect(document.activeElement).toBe(fixture.nativeElement.querySelector('.bell'));
  });

  it('shows the linked round baseline and session counts in a stored benchmark notification', async () => {
    service.list.mockResolvedValue({ content: [{ ...item(9, true), type: 'benchmark_result_ready',
      body: 'Test worker · 9 successful configurations\nBenchmark completed.\nProduction settings restored.\n'
        + 'Benchmark #62. Median 38647.7 → 38647.7 ms, p95 56482.6 → 56482.6 ms (baseline → result). No parameter changes.',
      payload: { model_id: 1, benchmark_id: 62, baseline_id: 62, selection_policy: 'end_to_end_latency_v1', rounds: 2,
        successful_configurations: 9, status: 'completed', production_adoption: null },
    }], last: true });
    await bell.toggle();
    fixture.detectChanges();
    fixture.nativeElement.querySelector('.item__more').click();
    await fixture.whenStable();
    const dialog = document.querySelector<HTMLElement>('[role=dialog][aria-modal=true]')!;
    const report = dialog.querySelector('.detail__body')?.textContent;
    expect(report).toContain('9 successful measurements across 2 rounds');
    expect(report).toContain('No new settings adopted.');
    expect(report).toContain('Round baseline #62. Median 38.6 s, p95 56.5 s. No qualifying trial was recorded in this round.');
    expect(dialog.querySelector('a')?.getAttribute('href')).toBe('/models/1/details?tab=performance&benchmark=62');
  });

  it('keeps the complete message after the card leaves Unread and restores focus to that filter', async () => {
    const note = { ...item(1), body: 'First line\nSecond line\nThird line\nLast line' };
    const page = { content: [note], last: true };
    service.list.mockResolvedValueOnce(page).mockResolvedValueOnce(page)
      .mockResolvedValueOnce({ content: [], last: true });
    await bell.toggle();
    await bell.setFilter(true);
    fixture.detectChanges();
    fixture.nativeElement.querySelector('.item__more').click();
    await fixture.whenStable();
    expect(bell.items()).toEqual([]);
    const dialog = document.querySelector<HTMLElement>('[aria-modal=true]')!;
    expect(dialog.querySelector('.detail__body')?.textContent).toBe(note.body);
    dialog.querySelector<HTMLButtonElement>('[aria-label="Close notification"]')!.click();
    await fixture.whenStable();
    expect(bell.open()).toBe(true);
    expect(document.activeElement).toBe(fixture.nativeElement.querySelector('.tab--active'));
  });

  it('can follow the benchmark from the open full message', async () => {
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
    service.list.mockResolvedValue({ content: [{ ...item(9), type: 'benchmark_result_ready',
      payload: { model_id: 1, benchmark_id: 115 } }], last: true });
    await bell.toggle();
    fixture.detectChanges();
    fixture.nativeElement.querySelector('.item__more').click();
    await fixture.whenStable();
    document.querySelector<HTMLAnchorElement>('[aria-modal=true] a')!.click();
    await fixture.whenStable();
    expect(navigate.mock.calls[0][0].toString()).toBe('/models/1/details?tab=performance&benchmark=115');
    expect(service.markRead).toHaveBeenCalledTimes(1);
    expect(bell.open()).toBe(false);
    expect(document.querySelector('[aria-modal=true]')).toBeNull();
  });

  it('keeps benchmark navigation available when marking it read fails', async () => {
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigateByUrl').mockResolvedValue(true);
    service.markRead.mockRejectedValue(new Error('offline'));
    service.list.mockResolvedValue({ content: [{ ...item(9), type: 'benchmark_result_ready',
      payload: { model_id: 1, benchmark_id: 115 } }], last: true });
    await bell.toggle();
    fixture.detectChanges();
    fixture.nativeElement.querySelector('.item__link').click();
    expect(navigate).toHaveBeenCalled();
  });

  it('fetches the next page when scrolled to the end, and only then', async () => {
    service.list.mockResolvedValueOnce({ content: [item(3)], total_elements: 2, total_pages: 2, number: 0, last: false });
    await bell.toggle();
    service.list.mockResolvedValueOnce({ content: [item(4, true)], total_elements: 2, total_pages: 2, number: 1, last: true });

    bell.onScroll({ target: { scrollHeight: 1000, scrollTop: 0, clientHeight: 400 } } as unknown as Event);
    expect(service.list).toHaveBeenCalledTimes(1);

    bell.onScroll({ target: { scrollHeight: 1000, scrollTop: 560, clientHeight: 400 } } as unknown as Event);
    await vi.waitFor(() => expect(bell.items().map((n) => n.id)).toEqual([3, 4]));
    expect(service.list).toHaveBeenLastCalledWith({ unreadOnly: false, page: 1, size: 15 });
  });

  it('drops a response from a filter the user already left', async () => {
    let resolveAll!: (page: unknown) => void;
    service.list.mockReturnValueOnce(new Promise((r) => (resolveAll = r)));
    const opening = bell.toggle();
    service.list.mockResolvedValueOnce({ content: [item(2)], total_elements: 1, total_pages: 1, number: 0, last: true });
    await bell.setFilter(true);
    resolveAll({ content: [item(1, true), item(5, true)], total_elements: 2, total_pages: 2, number: 0, last: false });
    await opening;

    expect(bell.items().map((n) => n.id)).toEqual([2]);
    expect(bell.hasMore()).toBe(false);
  });

  it('retries the same page after a failed load', async () => {
    service.list.mockResolvedValueOnce({ content: [item(3)], total_elements: 2, total_pages: 2, number: 0, last: false });
    await bell.toggle();
    service.list.mockRejectedValueOnce(new Error('offline'));
    await bell.loadMore();
    expect(bell.error()).not.toBeNull();

    service.list.mockResolvedValueOnce({ content: [item(4)], total_elements: 2, total_pages: 2, number: 1, last: true });
    await bell.loadMore();
    expect(service.list).toHaveBeenNthCalledWith(2, { unreadOnly: false, page: 1, size: 15 });
    expect(service.list).toHaveBeenNthCalledWith(3, { unreadOnly: false, page: 1, size: 15 });
    expect(bell.items().map((n) => n.id)).toEqual([3, 4]);
  });

  it('re-reads the unread view from the top after an item is read', async () => {
    const firstPage = Array.from({ length: 15 }, (_, i) => item(100 - i));
    service.list.mockResolvedValueOnce({ content: firstPage, total_elements: 30, total_pages: 2, number: 0, last: false });
    await bell.toggle();
    service.list.mockResolvedValueOnce({ content: firstPage, total_elements: 30, total_pages: 2, number: 0, last: false });
    await bell.setFilter(true);

    // Reading one item shrinks the server's unread set: page 1 would now skip
    // the old 16th item, so the view reloads from page 0 without the read one.
    service.list.mockResolvedValueOnce({ content: firstPage.slice(1), total_elements: 29, total_pages: 2, number: 0, last: false });
    await bell.markRead(bell.items()[0]);

    expect(service.list).toHaveBeenLastCalledWith({ unreadOnly: true, page: 0, size: 15 });
    expect(bell.items().map((n) => n.id)).not.toContain(100);
  });

  it('updates an obsolete notification in the open inbox without adding another card', async () => {
    await bell.toggle();
    service.latest.set({ ...bell.items()[0], read: true });
    fixture.detectChanges();
    expect(bell.items().map(n => [n.id, n.read])).toEqual([[2, true], [1, true]]);
    expect(service.markRead).not.toHaveBeenCalled();
  });

  it('prepends a pushed item once', async () => {
    await bell.toggle();
    service.latest.set(item(9));
    fixture.detectChanges();
    service.latest.set(item(9));
    fixture.detectChanges();
    expect(bell.items().map((n) => n.id)).toEqual([9, 2, 1]);
  });

  it('marks all read and empties the unread view', async () => {
    await bell.toggle();
    await bell.setFilter(true);
    service.list.mockResolvedValueOnce({ content: [], total_elements: 0, total_pages: 0, number: 0, last: true });
    await bell.markAllRead();
    expect(service.unreadCount()).toBe(0);
    expect(bell.items()).toEqual([]);
    expect(bell.loading()).toBe(false);
  });

  for (const unreadOnly of [false, true]) {
    it(`discards a page still loading when all are marked read (${unreadOnly ? 'Unread' : 'All'})`, async () => {
      service.list.mockResolvedValueOnce({ content: [item(3)], total_elements: 2, total_pages: 2, number: 0, last: false });
      await bell.toggle();
      if (unreadOnly) {
        service.list.mockResolvedValueOnce({ content: [item(3)], total_elements: 2, total_pages: 2, number: 0, last: false });
        await bell.setFilter(true);
      }
      let resolveOld!: (page: unknown) => void;
      service.list.mockReturnValueOnce(new Promise((r) => (resolveOld = r)));
      const olderPage = bell.loadMore();

      const afterMarkAll = unreadOnly ? [] : [item(3, true), item(4, true)];
      service.list.mockResolvedValueOnce({ content: afterMarkAll, total_elements: afterMarkAll.length, total_pages: 1, number: 0, last: true });
      await bell.markAllRead();
      resolveOld({ content: [item(4)], total_elements: 2, total_pages: 2, number: 1, last: true });
      await olderPage;

      expect(bell.items().filter((n) => !n.read)).toEqual([]);
      expect(bell.loading()).toBe(false);
    });
  }
});
