import { ChangeDetectionStrategy, Component, DestroyRef, inject, OnInit, signal } from '@angular/core';
import { DatePipe } from '@angular/common';
import { FormsModule } from '@angular/forms';
import { ActivatedRoute, Router, RouterLink } from '@angular/router';
import { takeUntilDestroyed } from '@angular/core/rxjs-interop';
import { AuditLogService } from '../../core/services/audit-log.service';
import {
  AUDIT_OUTCOME_LABEL, AuditEvent, AuditEventType, AuditFilters, LOCAL_SOURCE, PeerSource, auditOutcomeTone, buildLabel,
  outcomeLine,
} from '../../shared/models/audit-log.model';
import { shortTag } from '../../shared/models/deployment.model';
import { DataTableComponent } from '../../shared/components/data-table/data-table';
import { ErrorMessageComponent } from '../../shared/components/error-message/error-message';
import { StatusPill } from '../deployments/status-pill';

const ID_FIELDS = ['team_id', 'api_key_id', 'model_id', 'provider_id'] as const;
type IdField = typeof ID_FIELDS[number];
type Draft = Record<IdField | 'from' | 'to' | 'source', string> & { type: AuditEventType | '' };
const emptyDraft = (): Draft => ({ type: '', team_id: '', api_key_id: '', model_id: '', provider_id: '', source: '', from: '', to: '' });
const EVENT_TYPES: readonly string[] = ['permission', 'deployment'];
/** The longest source that the server takes as a filter. */
const MAX_SOURCE_LENGTH = 255;

/**
 * The Audit Log: the permission changes and the deployments in one history, newest first. A deployment is listed at the
 * time that it started, with the person who started it, the environment and the image tag, and how it ended. If other
 * environments are set, their deployments are listed too, as a copy that this environment keeps, and each can be
 * filtered by its source. The names of the environments come from the settings of this one; without a name the page
 * shows the host name.
 */
@Component({
  selector: 'app-audit-log',
  imports: [DatePipe, FormsModule, RouterLink, DataTableComponent, ErrorMessageComponent, StatusPill],
  templateUrl: './audit-log.html',
  styleUrl: './audit-log.scss',
  changeDetection: ChangeDetectionStrategy.OnPush,
})
export class AuditLog implements OnInit {
  private readonly service = inject(AuditLogService);
  private readonly route = inject(ActivatedRoute);
  private readonly router = inject(Router);
  private readonly destroyRef = inject(DestroyRef);
  private requestVersion = 0;
  private applied: AuditFilters = {};
  /** The cursor that each page was asked with. The server hands out the cursor of the next page with each page. */
  private cursors: (string | undefined)[] = [undefined];
  private retryPage = 0;
  private retryFilters: AuditFilters = {};

  readonly pageSize = 25;
  readonly localSource = LOCAL_SOURCE;
  readonly typeOptions: { value: AuditEventType | ''; label: string }[] = [
    { value: '', label: 'All events' },
    { value: 'permission', label: 'Permission changes' },
    { value: 'deployment', label: 'Deployments' },
  ];
  readonly idFields: { key: IdField; label: string }[] = [
    { key: 'team_id', label: 'Team ID' }, { key: 'api_key_id', label: 'API key ID' },
    { key: 'model_id', label: 'Model ID' }, { key: 'provider_id', label: 'Provider ID' },
  ];
  readonly causes = { direct: 'Direct edit', cascade: 'Cascade', migration: 'Migration', repair: 'One-click repair' };
  readonly roles: Record<string, string> = { logos_admin: 'Logos Admin', app_admin: 'App Admin', app_developer: 'App Developer' };
  readonly outcomeLabel = AUDIT_OUTCOME_LABEL;
  readonly outcomeTone = auditOutcomeTone;
  readonly shortTag = shortTag;
  readonly buildLabel = buildLabel;
  readonly outcomeLine = outcomeLine;
  readonly events = signal<AuditEvent[]>([]);
  /** The other environments that this one keeps a copy of. Empty if it reads none: then the page has no source filter. */
  readonly sources = signal<PeerSource[]>([]);
  /** The name of this environment, such as Prod, if the settings give one. */
  readonly environmentName = signal<string | null>(null);
  readonly loading = signal(true);
  readonly error = signal('');
  readonly validationError = signal('');
  readonly pageIndex = signal(0);
  readonly hasMore = signal(false);
  draft = emptyDraft();

  constructor() {
    this.destroyRef.onDestroy(() => this.requestVersion++);
    this.route.queryParamMap.pipe(takeUntilDestroyed()).subscribe(params => {
      this.draft = emptyDraft();
      const type = params.get('type');
      if (type !== null && EVENT_TYPES.includes(type)) this.draft.type = type as AuditEventType;
      const source = params.get('source');
      if (source !== null && source.trim() !== '' && source.length <= MAX_SOURCE_LENGTH) this.draft.source = source;
      for (const key of ID_FIELDS) this.draft[key] = params.get(key) ?? '';
      for (const key of ['from', 'to'] as const) {
        const iso = params.get(key);
        if (iso) this.draft[key] = this.localDateTime(iso);
      }
      void this.applyFilters(false);
    });
  }

  /** Loads the list of other environments next to the first page: the log does not wait for it. */
  ngOnInit(): void {
    void this.refreshSources();
  }

  /**
   * Team, key, model and provider name permissions. A deployment has none of them, and another environment has no
   * permission changes in this log, so these filters are off for both.
   */
  idFiltersOff(): boolean {
    return this.draft.type === 'deployment' || this.otherEnvironment();
  }

  /** Whether the filter names another environment. */
  otherEnvironment(): boolean {
    return this.draft.source !== '' && this.draft.source !== LOCAL_SOURCE;
  }

  async applyFilters(updateUrl = true): Promise<void> {
    ++this.requestVersion;
    const filters: AuditFilters = {};
    this.validationError.set('');
    if (this.draft.type) filters.type = this.draft.type;
    if (this.draft.source) filters.source = this.draft.source;
    if (!this.idFiltersOff()) {
      for (const key of ID_FIELDS) {
        const value = this.draft[key].trim();
        if (!value) continue;
        if (!/^\d+$/.test(value) || !Number.isSafeInteger(Number(value)) || Number(value) < 1 || Number(value) > 2147483647) {
          this.validationError.set('Enter positive whole-number IDs.');
          this.loading.set(false);
          return;
        }
        filters[key] = Number(value);
      }
      if (filters.model_id && filters.provider_id) {
        this.validationError.set('Filter by one target: a model or a provider.');
        this.loading.set(false);
        return;
      }
    }
    for (const key of ['from', 'to'] as const) {
      if (!this.draft[key]) continue;
      const date = new Date(this.draft[key]);
      if (Number.isNaN(date.getTime())) {
        this.validationError.set('Enter a valid date and time.');
        this.loading.set(false);
        return;
      }
      filters[key] = date.toISOString();
    }
    if (filters.from && filters.to && filters.from >= filters.to) {
      this.validationError.set('The end of the time range must be after its start.');
      this.loading.set(false);
      return;
    }
    if (updateUrl) {
      // The route subscription loads the new filters, including browser back/forward.
      const changed = await this.router.navigate([], { relativeTo: this.route, queryParams: filters });
      if (changed) return;
    }
    await this.load(filters, 0);
  }

  reset(): void {
    this.draft = emptyDraft();
    void this.applyFilters();
  }

  setType(type: AuditEventType | ''): void {
    this.draft.type = type;
    void this.applyFilters();
  }

  /** `''` for all environments, {@link LOCAL_SOURCE} for this one, or the host name of another. */
  setSource(source: string): void {
    this.draft.source = source;
    void this.applyFilters();
  }

  filterBy(key: IdField, id: number): void {
    this.draft[key] = String(id);
    if (key === 'model_id') this.draft.provider_id = '';
    if (key === 'provider_id') this.draft.model_id = '';
    void this.applyFilters();
  }

  /**
   * Paging is blocked while an error is shown: after a failed filter change the
   * page state still belongs to the previous filters, and paging would show
   * their history under the new filter. Retry loads the filters that failed.
   */
  next(): void {
    if (this.loading() || this.error() || !this.hasMore()) return;
    void this.load(this.applied, this.pageIndex() + 1);
  }

  previous(): void {
    if (!this.loading() && !this.error() && this.pageIndex() > 0) void this.load(this.applied, this.pageIndex() - 1);
  }

  retry(): void { void this.load(this.retryFilters, this.retryPage); }

  /** An entry of another environment can have the id of one here, so the source is part of the key. */
  eventKey(event: AuditEvent): string {
    return event.type === 'permission'
      ? `permission-${event.permission.id}`
      : `deployment-${event.source}-${event.deployment.id}`;
  }

  /** The name that Logos holds of the user. A user who is gone has no name, but the id is still known. */
  actorName(event: AuditEvent): string {
    if (event.actor.name) return event.actor.name;
    return event.actor.user_id === null ? 'Unknown' : `User #${event.actor.user_id}`;
  }

  /** A change that Logos made itself: a cascade of a deletion or a migration of the database. */
  isSystem(event: AuditEvent): boolean {
    return event.actor.role === 'system';
  }

  private async load(filters: AuditFilters, page: number): Promise<void> {
    const version = ++this.requestVersion;
    this.retryFilters = filters;
    this.retryPage = page;
    this.error.set('');
    this.loading.set(true);
    if (page === 0 && JSON.stringify(filters) !== JSON.stringify(this.applied)) {
      this.events.set([]);
      this.hasMore.set(false);
    }
    // The state of the reads goes stale while the page is open: look again when the first page is asked for.
    if (page === 0 && this.sources().length > 0) void this.refreshSources();
    try {
      const result = await this.service.list(filters, page === 0 ? undefined : this.cursors[page], this.pageSize);
      if (version !== this.requestVersion) return;
      this.events.set(result.events);
      this.hasMore.set(result.next_cursor !== null);
      this.pageIndex.set(page);
      this.applied = filters;
      if (page === 0) this.cursors = [undefined];
      this.cursors[page + 1] = result.next_cursor ?? undefined;
    } catch {
      if (version === this.requestVersion) this.error.set('Could not load the audit log. Please try again.');
    } finally {
      if (version === this.requestVersion) this.loading.set(false);
    }
  }

  /** The log works without the list of other environments, so a failure leaves the list as it was. */
  private async refreshSources(): Promise<void> {
    try {
      const sources = await this.service.sources();
      this.sources.set(sources.peers);
      this.environmentName.set(sources.name ?? null);
    } catch {
      // No source filter and no state of the reads, until the next try.
    }
  }

  private localDateTime(iso: string): string {
    const date = new Date(iso);
    if (Number.isNaN(date.getTime())) return iso;
    const pad = (value: number) => String(value).padStart(2, '0');
    return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`;
  }
}
