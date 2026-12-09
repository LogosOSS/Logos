import {
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  HostListener,
  OnDestroy,
  OnInit,
  effect,
  inject,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { NgTemplateOutlet } from '@angular/common';
import { TumAetUiDialogComponent } from '@tumaet/ui-angular';
import {
  AppNotification,
  NotificationService,
  notificationMeta,
} from '../../../core/services/notification.service';
import { formatDateTime, formatRelativeTime } from '../../utils/date';
import { RouterLink } from '@angular/router';
import { isCloudBillingNotice, isDeploymentNotice, notificationBody, notificationPreview, notificationExternalUrl, notificationTarget } from '../../../core/services/notification-target';

const PAGE_SIZE = 15;
/** Start loading the next page this close (px) to the end of the list. */
const LOAD_MORE_THRESHOLD_PX = 80;

/**
 * The bell in the top bar and its popover — the only place notifications are
 * shown. Badge with the unread count; the popover lists everything addressed
 * to the user, newest first, with an All/Unread filter, click-to-read, "mark
 * all as read", and older items loaded as the list is scrolled. Items pushed
 * over the live socket appear at the top while it is open.
 *
 * It lives in the shell, so it owns the notification service's live
 * connection for the whole session.
 */
@Component({
  selector: 'app-notification-bell',
  standalone: true,
  imports: [NgTemplateOutlet, RouterLink, TumAetUiDialogComponent],
  templateUrl: './notification-bell.html',
  styleUrl: './notification-bell.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class NotificationBell implements OnInit, OnDestroy {
  notifications = inject(NotificationService);
  private host = inject(ElementRef<HTMLElement>);
  private bellButton = viewChild.required<ElementRef<HTMLButtonElement>>('bellButton');
  private unreadFilter = viewChild<ElementRef<HTMLButtonElement>>('unreadFilter');
  private detailTrigger?: HTMLButtonElement;

  open = signal(false);
  unreadOnly = signal(false);
  items = signal<AppNotification[]>([]);
  detail = signal<AppNotification | null>(null);
  loading = signal(false);
  hasMore = signal(false);
  error = signal<string | null>(null);
  /** Pages already shown; the next fetch asks for this one. */
  private page = 0;
  /**
   * Bumped by every reload. A response from an older generation (a filter
   * switched while it was in flight) is dropped instead of mixed in.
   */
  private generation = 0;

  readonly isCloudBillingNotice = isCloudBillingNotice;
  readonly isDeploymentNotice = isDeploymentNotice;
  readonly meta = notificationMeta;
  readonly age = formatRelativeTime;
  readonly dateTime = formatDateTime;
  readonly target = notificationTarget;
  readonly externalUrl = notificationExternalUrl;
  readonly previewFor = notificationPreview;
  readonly bodyFor = notificationBody;

  constructor() {
    effect(() => {
      const pushed = this.notifications.latest();
      if (!pushed) return;
      untracked(() => {
        if (pushed.read) {
          if (this.detail()?.id === pushed.id) this.detail.set(pushed);
          if (this.unreadOnly() && this.open()) void this.reload();
          else this.items.update(list => list.map(item => item.id === pushed.id ? pushed : item));
          return;
        }
        if (this.items().some((n) => n.id === pushed.id)) return;
        this.items.update((list) => [pushed, ...list]);
      });
    });
  }

  ngOnInit(): void {
    this.notifications.start();
  }

  ngOnDestroy(): void {
    this.notifications.stop();
  }

  badgeLabel(): string {
    const n = this.notifications.unreadCount();
    return n > 99 ? '99+' : String(n);
  }

  async toggle(): Promise<void> {
    if (this.open()) {
      this.open.set(false);
      return;
    }
    this.open.set(true);
    await this.reload();
  }

  async setFilter(unreadOnly: boolean): Promise<void> {
    if (this.unreadOnly() === unreadOnly) return;
    this.unreadOnly.set(unreadOnly);
    await this.reload();
  }

  async reload(): Promise<void> {
    this.generation++;
    this.page = 0;
    this.items.set([]);
    this.hasMore.set(false);
    this.loading.set(false);
    await this.fetch();
  }

  onScroll(event: Event): void {
    const el = event.target as HTMLElement;
    if (el.scrollHeight - el.scrollTop - el.clientHeight < LOAD_MORE_THRESHOLD_PX) {
      void this.loadMore();
    }
  }

  async loadMore(): Promise<void> {
    if (this.loading() || !this.hasMore()) return;
    await this.fetch();
  }

  private async fetch(): Promise<void> {
    const generation = this.generation;
    const page = this.page;
    this.loading.set(true);
    this.error.set(null);
    try {
      const result = await this.notifications.list({
        unreadOnly: this.unreadOnly(),
        page,
        size: PAGE_SIZE,
      });
      if (generation !== this.generation) return;
      const known = new Set(this.items().map((n) => n.id));
      this.items.update((list) => [...list, ...result.content.filter((n) => !known.has(n.id))]);
      this.hasMore.set(!result.last);
      // Only a page that arrived moves the cursor; a failed one is retried.
      this.page = page + 1;
    } catch {
      if (generation === this.generation) this.error.set('Could not load notifications.');
    } finally {
      if (generation === this.generation) this.loading.set(false);
    }
  }

  followLink(item: AppNotification): void {
    void this.markRead(item);
    this.detail.set(null);
    this.detailTrigger = undefined;
    this.open.set(false);
  }

  /** A deployment card has nothing more to show than the card: a click only reads it; its link opens the deployment. */
  openCard(item: AppNotification, trigger: HTMLButtonElement): void {
    if (isDeploymentNotice(item.type)) {
      void this.markRead(item);
      return;
    }
    this.showDetails(item, trigger);
  }

  showDetails(item: AppNotification, trigger: HTMLButtonElement): void {
    this.detailTrigger = trigger;
    this.detail.set(item);
    void this.markRead(item);
  }

  closeDetails(): void {
    this.detail.set(null);
    // Marking an item read can remove its opener even after this dialog closes.
    const trigger = this.unreadOnly() ? this.unreadFilter()?.nativeElement : this.detailTrigger;
    (trigger?.isConnected ? trigger : this.bellButton().nativeElement).focus();
    this.detailTrigger = undefined;
  }

  async markRead(item: AppNotification): Promise<void> {
    if (item.read) return;
    try {
      await this.notifications.markRead(item);
    } catch {
      this.error.set('Could not mark the notification as read.');
      return;
    }
    if (this.unreadOnly()) {
      // The server's unread set just shrank, so page offsets moved: re-read
      // from the top rather than skip an item on the next page.
      await this.reload();
    } else {
      this.items.update((list) => list.map((n) => (n.id === item.id ? { ...n, read: true } : n)));
    }
  }

  async markAllRead(): Promise<void> {
    try {
      await this.notifications.markAllRead();
    } catch {
      this.error.set('Could not mark notifications as read.');
      return;
    }
    // A fresh read of the current filter discards any page still in flight
    // and resets loading and paging together.
    await this.reload();
  }

  @HostListener('document:click', ['$event'])
  onDocumentClick(event: MouseEvent): void {
    if (this.open() && !this.detail() && !this.host.nativeElement.contains(event.target as Node)) {
      this.open.set(false);
    }
  }

  @HostListener('document:keydown.escape', ['$event'])
  onEscape(event: Event): void {
    if (!this.open() || this.detail() || event.defaultPrevented) return;
    this.open.set(false);
    this.bellButton().nativeElement.focus();
  }
}
