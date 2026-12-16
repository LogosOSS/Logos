import {
  Component,
  computed,
  inject,
  signal,
  OnInit,
  OnDestroy,
  ChangeDetectionStrategy,
} from '@angular/core';
import { HttpClient, HttpErrorResponse } from '@angular/common/http';
import { DestroyRef } from '@angular/core';
import { takeUntilDestroyed } from '@angular/core/rxjs-interop';
import { timer, switchMap, catchError, of, Subscription } from 'rxjs';
import { FormsModule } from '@angular/forms';
import { TitleCasePipe } from '@angular/common';
import { ModalFormComponent } from '../../shared/components/modal/modal-form/modal-form';
import { ModalConfirmComponent } from '../../shared/components/modal/modal-confirm/modal-confirm';
import { ModelManagementService, ModelCapability } from '../../core/services/model-management.service';
import {
  Model,
  AddModelPayload,
  UpdateModelPayload,
  ModelAliasEntry,
} from '../../shared/models/model.model';
import { SearchInputComponent } from '../../shared/components/search-input/search-input';
import { DataTableComponent } from '../../shared/components/data-table/data-table';
import { ErrorMessageComponent } from '../../shared/components/error-message/error-message';
import { ModelProfileRadarComponent } from '../../shared/components/model-profile-radar/model-profile-radar';
import { ModelRequests } from '../model-requests/model-requests';
import { AuthService } from '../../core/auth/services/auth.service';
import { ActivatedRoute, Router } from '@angular/router';
import {
  daysSince,
  formatLastUsedParts,
  type LastUsedParts,
} from '../../shared/utils/date';

interface NightlySchedule {
  model_id: number; model_provider_id: number; provider_name: string;
  state: 'next' | 'queued' | 'recent' | 'blocked' | 'disabled' | 'waiting' | 'busy';
  reason: string; last_run_date: string | null; recent_success: boolean; next_date?: string | null;
}

const PROFILE_AXES = ['latency', 'quality', 'price'] as const;

type AliasDialog = 'add' | 'edit';

/** The `error` text of a rejected model write, such as an alias collision. */
function badRequestMessage(error: unknown): string | null {
  if (error instanceof HttpErrorResponse && error.status === 400) {
    const message = (error.error as { error?: unknown } | null)?.error;
    if (typeof message === 'string' && message.trim()) return message;
  }
  return null;
}

function plural(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? '' : 's'}`;
}

/** The two sections of the models page; `active` is the default. */
type ModelsTab = 'active' | 'requests';

@Component({
  selector: 'app-models',
  standalone: true,
  imports: [
    FormsModule,
    TitleCasePipe,
    ModalFormComponent,
    ModalConfirmComponent,
    SearchInputComponent,
    DataTableComponent,
    ErrorMessageComponent,
    ModelProfileRadarComponent,
    ModelRequests,
  ],
  templateUrl: './models.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './models.scss',
})
export class Models implements OnInit, OnDestroy {
  private http = inject(HttpClient);
  private destroyRef = inject(DestroyRef);
  nightly = signal<{ schedules: NightlySchedule[]; next_date: string } | null>(null);
  nightlyError = signal(false);
  readonly nightlyLabels = { next: 'Next night', queued: 'In rotation', recent: 'Tested recently',
    busy: 'In progress', blocked: 'Blocked', disabled: 'Off', waiting: 'Waiting' };

  nightlyFor(modelId: number): NightlySchedule[] {
    return this.nightly()?.schedules.filter(row => row.model_id === modelId) ?? [];
  }

  openPerformance(model: Model): void {
    this.router.navigate(['/models', model.id, 'details'], { queryParams: { tab: 'performance' } });
  }

  nightlyDetail(row: NightlySchedule): string {
    const nextDate = row.next_date ?? this.nightly()?.next_date;
    return `${row.provider_name}: ${row.reason}${row.state === 'next' && nextDate ? ' · ' + nextDate : ''}`
      + (row.last_run_date ? ` · Last attempt: ${row.last_run_date}` : '')
      + (row.recent_success ? ' · Successful measurement in the last 7 days' : '');
  }

  private modelService = inject(ModelManagementService);
  readonly role = inject(AuthService).role;
  private router = inject(Router);
  private route = inject(ActivatedRoute);

  // ── Tabs ──────────────────────────────────────────────────────────────────
  // Two tabs, because the page answers two unrelated questions: what Logos
  // serves right now, and what it is asked to serve next. The same split as
  // the statistics page: one question per tab.
  //
  // The active tab is mirrored into ?tab= so a link points at the section it
  // was copied from, and each switch is a history entry so Back returns to
  // the tab it came from.
  readonly TABS: ReadonlyArray<{ id: ModelsTab; label: string }> = [
    { id: 'active', label: 'Active models' },
    { id: 'requests', label: 'Model requests' },
  ];
  readonly activeTab = signal<ModelsTab>('active');
  private routeSub: Subscription | null = null;

  setActiveTab(tab: ModelsTab): void {
    if (this.activeTab() === tab) return;
    // The signal is not set here: the query-parameter subscription below owns
    // it, so a tab reached by Back, by a pasted link or by this click all take
    // the same path and cannot disagree.
    this.router.navigate([], {
      relativeTo: this.route,
      // The default stays out of the URL rather than decorating every link
      // with a parameter that changes nothing.
      queryParams: { tab: tab === 'active' ? null : tab },
      queryParamsHandling: 'merge',
    });
  }

  /** Resolves a ?tab= value, falling back to the default for anything unknown. */
  private tabFromParam(raw: string | null): ModelsTab {
    return this.TABS.some((t) => t.id === raw) ? (raw as ModelsTab) : 'active';
  }

  /**
   * A model without a single logged request for this long is highlighted as a
   * deprecation candidate.
   */
  private static readonly STALE_AFTER_DAYS = 30;

  readonly profileAxes = PROFILE_AXES;

  // ── List state ──────────────────────────────────────────────────────────
  models = signal<Model[]>([]);
  capabilities = signal<Record<number, ModelCapability>>({});
  private modelListVersion = 0;
  loading = signal(true);
  search = signal('');
  loadError = signal(false);
  /** Sort of the last-used column: unsorted, oldest first or newest first. */
  nightlySort = signal<'none' | 'asc' | 'desc'>('none');
  lastUsedSort = signal<'none' | 'asc' | 'desc'>('none');

  /** Sort direction for the table header; null while unsorted. */
  get lastUsedSortDirection(): 'asc' | 'desc' | null {
    const dir = this.lastUsedSort();
    return dir === 'asc' || dir === 'desc' ? dir : null;
  }

  // ── Delete modal ────────────────────────────────────────────────────────
  deleteTarget = signal<Model | null>(null);
  deleteLoading = signal(false);
  deleteError = signal(false);

  // ── Add modal ────────────────────────────────────────────────────────────
  addOpen = signal(false);
  addName = signal('');
  addDesc = signal('');
  addTags = signal('');
  addAliases = signal('');
  addWtLatency = signal('');
  addWtAccuracy = signal('');
  addWtCost = signal('');
  addWtQuality = signal('');
  addProfile = signal<Record<string, number>>({});
  addLoading = signal(false);
  addError = signal('');

  // ── Edit modal ────────────────────────────────────────────────────────────
  editTarget = signal<Model | null>(null);
  editName = signal('');
  editDesc = signal('');
  editTags = signal('');
  editAliases = signal('');
  editRecommendedDefault = signal(false);
  /** The model that carries the recommended default now, if any. */
  currentDefault = computed(() => this.models().find((m) => m.recommended_default) ?? null);
  /** The model the default moves away from on save, if the edit takes it over. */
  editDefaultMovesFrom = computed(() => {
    const target = this.editTarget();
    const current = this.currentDefault();
    return this.editRecommendedDefault() && target && current && current.id !== target.id ? current : null;
  });
  editWtLatency = signal('');
  editWtAccuracy = signal('');
  editWtCost = signal('');
  editWtQuality = signal('');
  editProfile = signal<Record<string, number>>({});
  editLoading = signal(false);
  editError = signal('');

  // ── Aliases across models ─────────────────────────────────────────────────
  /** Every alias by lower-case name; empty when the list could not be read. */
  aliasIndex = signal<Map<string, ModelAliasEntry>>(new Map());
  /** Whether the grant counts in {@link aliasIndex} are current. */
  aliasIndexState = signal<'loading' | 'loaded' | 'error'>('loading');
  private aliasIndexRequest = 0;
  /** Lower-case aliases of other models that move to the edited model on save. */
  addAliasMoves = signal<Set<string>>(new Set());
  editAliasMoves = signal<Set<string>>(new Set());
  /** Open while the admin confirms removing aliases that carry grants. */
  removeAliasesConfirm = signal(false);

  addForeignAliases = computed(() => this.foreignAliases(this.addAliases(), null));
  editForeignAliases = computed(() =>
    this.foreignAliases(this.editAliases(), this.editTarget()?.id ?? null),
  );

  /** Aliases of other models that are neither removed nor marked to move: saving would fail. */
  addBlockingAliases = computed(() =>
    this.addForeignAliases().filter((a) => !this.addAliasMoves().has(a.alias.toLowerCase())),
  );
  editBlockingAliases = computed(() =>
    this.editForeignAliases().filter((a) => !this.editAliasMoves().has(a.alias.toLowerCase())),
  );

  /** Aliases with grants that the edit removes; removing an alias deletes its grants. */
  editRemovedGrantedAliases = computed(() => {
    const target = this.editTarget();
    if (!target) return [];
    const kept = new Set(this.parseAliases(this.editAliases()).map((a) => a.toLowerCase()));
    return [...this.aliasIndex().values()].filter(
      (a) => a.model_id === target.id && !kept.has(a.alias.toLowerCase()) && a.team_grants + a.key_grants > 0,
    );
  });

  /**
   * True while the edit removes an alias but the grant counts are not loaded.
   * Without the counts the dialog cannot ask before it deletes grants, so the
   * save waits for them.
   */
  editAliasGrantsUnknown = computed(() => {
    const target = this.editTarget();
    if (!target || this.aliasIndexState() === 'loaded') return false;
    const kept = new Set(this.parseAliases(this.editAliases()).map((a) => a.toLowerCase()));
    return this.parseAliases(target.aliases ?? '').some((a) => !kept.has(a.toLowerCase()));
  });

  retryAliasIndex(): void {
    void this.loadAliasIndex();
  }

  grantSummary(alias: ModelAliasEntry): string {
    const parts: string[] = [];
    if (alias.team_grants > 0) parts.push(plural(alias.team_grants, 'team grant'));
    if (alias.key_grants > 0) parts.push(plural(alias.key_grants, 'key grant'));
    return parts.join(' and ');
  }

  /** The text of the removal confirmation, naming each alias and its grants. */
  removedAliasesMessage(): string {
    const list = this.editRemovedGrantedAliases()
      .map((a) => `${a.alias} (${this.grantSummary(a)})`)
      .join(', ');
    return `Removing an alias deletes its grants. Teams and keys that use only these grants lose access: ${list}.`;
  }

  isAliasMoveStaged(dialog: AliasDialog, alias: string): boolean {
    return this.aliasMoves(dialog)().has(alias.toLowerCase());
  }

  toggleAliasMove(dialog: AliasDialog, alias: string): void {
    const moves = this.aliasMoves(dialog);
    const next = new Set(moves());
    const key = alias.toLowerCase();
    if (next.has(key)) next.delete(key);
    else next.add(key);
    moves.set(next);
  }

  private aliasMoves(dialog: AliasDialog) {
    return dialog === 'add' ? this.addAliasMoves : this.editAliasMoves;
  }

  /** Entered aliases that another model carries now. */
  private foreignAliases(text: string, modelId: number | null): ModelAliasEntry[] {
    const index = this.aliasIndex();
    if (index.size === 0) return [];
    return this.parseAliases(text)
      .map((alias) => index.get(alias.toLowerCase()))
      .filter((entry): entry is ModelAliasEntry => !!entry && entry.model_id !== modelId);
  }

  private async loadAliasIndex(): Promise<void> {
    const request = ++this.aliasIndexRequest;
    this.aliasIndex.set(new Map());
    this.aliasIndexState.set('loading');
    try {
      const aliases = await this.modelService.getModelAliases();
      if (request !== this.aliasIndexRequest) return;
      this.aliasIndex.set(new Map(aliases.map((a) => [a.alias.toLowerCase(), a])));
      this.aliasIndexState.set('loaded');
    } catch {
      // Without the list the dialog offers no move, the server rejects a
      // collision, and a removal of an alias waits for a retry.
      if (request === this.aliasIndexRequest) this.aliasIndexState.set('error');
    }
  }

  /** Names of the entered aliases of other models that the admin marked to move. */
  private stagedMoves(entries: ModelAliasEntry[], moves: Set<string>): string[] {
    return entries.filter((entry) => moves.has(entry.alias.toLowerCase())).map((entry) => entry.alias);
  }

  // ── Computed ─────────────────────────────────────────────────────────────
  filteredModels = computed(() => {
    const q = this.search().toLowerCase().trim();
    const list = q
      ? this.models().filter(
          (m) =>
            m.name.toLowerCase().includes(q) ||
            (m.description ?? '').toLowerCase().includes(q) ||
            (m.tags ?? '').toLowerCase().includes(q) ||
            (m.aliases ?? '').toLowerCase().includes(q),
        )
      : this.models();
    const nightlyDir = this.nightlySort();
    if (nightlyDir !== 'none') {
      const priority: Record<NightlySchedule['state'], number> = {
        busy: 0, next: 1, queued: 2, recent: 3, waiting: 4, blocked: 5, disabled: 6,
      };
      // A model can have several providers; its most immediate status determines its position.
      const rank = (id: number) => Math.min(6, ...this.nightlyFor(id).map(row => priority[row.state]));
      return [...list].sort((a, b) =>
        (nightlyDir === 'asc' ? rank(a.id) - rank(b.id) : rank(b.id) - rank(a.id))
        || a.name.localeCompare(b.name));
    }
    const dir = this.lastUsedSort();
    if (dir === 'none') return list;
    // ISO-8601 UTC timestamps sort lexicographically; the empty string (never
    // used) lands first in ascending order, surfacing the quietest models.
    return [...list].sort((a, b) =>
      dir === 'asc'
        ? (a.last_used_at ?? '').localeCompare(b.last_used_at ?? '')
        : (b.last_used_at ?? '').localeCompare(a.last_used_at ?? ''),
    );
  });

  addValid = computed(() => this.addName().trim().length > 0);

  profileValue(profile: Record<string, number>, axis: string): number | '' {
    const v = profile[axis];
    return typeof v === 'number' ? v : '';
  }

  hasProfileRatings(model: Model): boolean {
    const ratings = model.profile_ratings;
    return !!ratings && Object.keys(ratings).length > 0;
  }

  setProfileAxis(
    target: 'add' | 'edit',
    axis: string,
    raw: string,
  ): void {
    const n = Number(raw);
    const sig = target === 'add' ? this.addProfile : this.editProfile;
    sig.update((prev) => {
      const next = { ...prev };
      if (!raw || Number.isNaN(n) || n < 1 || n > 5) {
        delete next[axis];
      } else {
        next[axis] = Math.round(n);
      }
      return next;
    });
  }

  /**
   * Splits the comma-separated alias input into a clean list. Aliases are
   * trimmed, de-duplicated case-insensitively, and empty entries are dropped.
   */
  private parseAliases(text: string): string[] {
    const seen = new Set<string>();
    const aliases: string[] = [];
    for (const raw of text.split(',')) {
      const alias = raw.trim();
      if (!alias) continue;
      const key = alias.toLowerCase();
      if (seen.has(key)) continue;
      seen.add(key);
      aliases.push(alias);
    }
    return aliases;
  }

  ngOnInit(): void {
    // Subscribed, not read once: Angular reuses this component for a
    // query-parameter navigation, so a snapshot read in ngOnInit would leave
    // the URL naming one tab while the page still showed the other.
    this.activeTab.set(this.tabFromParam(this.route.snapshot.queryParamMap.get('tab')));
    this.routeSub = this.route.queryParamMap.subscribe((params) => {
      this.activeTab.set(this.tabFromParam(params.get('tab')));
    });

    void this.fetchModels();
    if (this.role() === 'logos_admin') {
      timer(0, 30000).pipe(
        switchMap(() => this.http.post<{ schedules: NightlySchedule[]; next_date: string }>(
          '/api/logosdb/model_benchmarks/nightly/overview', {}).pipe(catchError(() => of(null)))),
        takeUntilDestroyed(this.destroyRef),
      ).subscribe(value => { this.nightly.set(value); this.nightlyError.set(value === null); });
    }
  }

  ngOnDestroy(): void {
    this.routeSub?.unsubscribe();
    this.routeSub = null;
  }

  async fetchModels(): Promise<void> {
    const version = ++this.modelListVersion;
    this.loading.set(true);
    this.loadError.set(false);

    let models: Model[];
    try {
      models = await this.modelService.getModels();
      if (version !== this.modelListVersion) return;
      this.models.set(models);
    } catch {
      if (version === this.modelListVersion) this.loadError.set(true);
      return;
    } finally {
      if (version === this.modelListVersion) this.loading.set(false);
    }

    try {
      const capabilities = models.length
        ? await this.modelService.getModelCapabilities(models.map(model => model.id))
        : {};
      if (version === this.modelListVersion) this.capabilities.set(capabilities);
    } catch {
      if (version === this.modelListVersion) this.capabilities.set({});
    }
  }
      
  getCapabilities(modelId: number): ModelCapability | undefined {
    return this.capabilities()[modelId];
  }

  // ── Last used ─────────────────────────────────────────────────────────────
  /** Cycles unsorted → oldest first (deprecation candidates) → newest first. */
  toggleSort(column: number): void {
    if (column === 7) {
      this.lastUsedSort.set('none');
      this.nightlySort.update(dir => dir === 'none' ? 'asc' : dir === 'asc' ? 'desc' : 'none');
    } else {
      this.toggleLastUsedSort();
    }
  }

  toggleLastUsedSort(): void {
    this.nightlySort.set('none');
    this.lastUsedSort.update((dir) => (dir === 'none' ? 'asc' : dir === 'asc' ? 'desc' : 'none'));
  }

  formatLastUsed(iso: string | null | undefined): LastUsedParts {
    return formatLastUsedParts(iso);
  }

  isStaleModel(iso: string | null | undefined): boolean {
    return iso == null || daysSince(iso) >= Models.STALE_AFTER_DAYS;
  }

  /** Tooltip explaining why the model is highlighted; null while it is fresh. */
  lastUsedTooltip(iso: string | null | undefined): string | null {
    if (!this.isStaleModel(iso)) return null;
    if (iso == null) return 'Never used';
    return `Not used for ${daysSince(iso)} days`;
  }

  openModel(model: Model): void {
    this.router.navigate(['/models', model.id, 'details']);
  }

  // ── Delete flow ───────────────────────────────────────────────────────────
  openDeleteDialog(model: Model): void {
    this.deleteTarget.set(model);
    this.deleteError.set(false);
  }

  closeDeleteDialog(): void {
    if (this.deleteLoading()) return;
    this.deleteTarget.set(null);
  }

  async confirmDelete(): Promise<void> {
    const target = this.deleteTarget();
    if (!target || this.deleteLoading()) return;
    this.deleteLoading.set(true);
    this.deleteError.set(false);
    try {
      await this.modelService.deleteModel(target.id);
      this.models.update((list) => list.filter((m) => m.id !== target.id));
      this.deleteTarget.set(null);
    } catch {
      this.deleteError.set(true);
    } finally {
      this.deleteLoading.set(false);
    }
  }

  // ── Add flow ──────────────────────────────────────────────────────────────
  openAddDialog(): void {
    this.addName.set('');
    this.addDesc.set('');
    this.addTags.set('');
    this.addAliases.set('');
    this.addWtLatency.set('');
    this.addWtAccuracy.set('');
    this.addWtCost.set('');
    this.addWtQuality.set('');
    this.addProfile.set({});
    this.addError.set('');
    this.addAliasMoves.set(new Set());
    this.addOpen.set(true);
    void this.loadAliasIndex();
  }

  closeAddDialog(): void {
    if (this.addLoading()) return;
    this.addOpen.set(false);
  }

  async submitAdd(): Promise<void> {
    if (!this.addValid() || this.addLoading() || this.addBlockingAliases().length > 0) return;
    this.addLoading.set(true);
    this.addError.set('');

    // Aliases of other models move after the model exists, in one transaction
    // with the weights.
    const moves = this.addAliasMoves();
    const moveAliases = this.stagedMoves(this.addForeignAliases(), moves);
    const payload: AddModelPayload = {
      name: this.addName().trim(),
      description: this.addDesc().trim() || undefined,
      tags: this.addTags().trim() || undefined,
      aliases: this.parseAliases(this.addAliases()).filter((a) => !moves.has(a.toLowerCase())),
    };

    const wtLatency = this.addWtLatency() ? Number(this.addWtLatency()) : undefined;
    const wtAccuracy = this.addWtAccuracy() ? Number(this.addWtAccuracy()) : undefined;
    const wtCost = this.addWtCost() ? Number(this.addWtCost()) : undefined;
    const wtQuality = this.addWtQuality() ? Number(this.addWtQuality()) : undefined;
    const profile = this.addProfile();
    const hasWeights =
      wtLatency != null || wtAccuracy != null || wtCost != null || wtQuality != null;
    const hasProfile = Object.keys(profile).length > 0;

    try {
      const newModelId = await this.modelService.addModel(payload);
      if (moveAliases.length > 0 || hasWeights || hasProfile) {
        try {
          await this.modelService.updateModel({
            model_id: newModelId,
            weight_latency: wtLatency,
            weight_accuracy: wtAccuracy,
            weight_cost: wtCost,
            weight_quality: wtQuality,
            ...(hasProfile ? { profile_ratings: profile } : {}),
            ...(moveAliases.length > 0 ? { move_aliases: moveAliases } : {}),
          });
        } catch (error) {
          await this.fetchModels();
          this.addOpen.set(false);
          this.addLoading.set(false);
          this.editAfterFailedMove(newModelId, this.addAliases(), error);
          return;
        }
      }
      await this.fetchModels();
      this.addOpen.set(false);
    } catch (error) {
      this.addError.set(badRequestMessage(error) ?? 'Failed to add model, please try again.');
    } finally {
      this.addLoading.set(false);
    }
  }

  /** The model exists but its alias moves and weights were not saved: continue in its editor. */
  private editAfterFailedMove(modelId: number, aliasText: string, error: unknown): void {
    const created = this.models().find((m) => m.id === modelId);
    if (!created) return;
    this.openEditDialog(created);
    this.editAliases.set(aliasText);
    this.editError.set(
      badRequestMessage(error) ??
        'The model was created, but its alias moves and weights were not saved. Enter them again and save.',
    );
  }

  // ── Edit flow ─────────────────────────────────────────────────────────────
  openEditDialog(model: Model): void {
    this.editTarget.set(model);
    this.editName.set(model.name ?? '');
    this.editDesc.set(model.description ?? '');
    this.editTags.set(model.tags ?? '');
    this.editAliases.set(model.aliases ?? '');
    this.editRecommendedDefault.set(model.recommended_default === true);
    this.editWtLatency.set(model.weight_latency != null ? String(model.weight_latency) : '');
    this.editWtAccuracy.set(model.weight_accuracy != null ? String(model.weight_accuracy) : '');
    this.editWtCost.set(model.weight_cost != null ? String(model.weight_cost) : '');
    this.editWtQuality.set(model.weight_quality != null ? String(model.weight_quality) : '');
    this.editProfile.set({ ...(model.profile_ratings ?? {}) });
    this.editError.set('');
    this.editAliasMoves.set(new Set());
    this.removeAliasesConfirm.set(false);
    void this.loadAliasIndex();
  }

  closeEditDialog(): void {
    if (this.editLoading()) return;
    this.editTarget.set(null);
  }

  async submitEdit(confirmedRemoval = false): Promise<void> {
    const target = this.editTarget();
    if (!target || this.editLoading() || this.editBlockingAliases().length > 0 || this.editAliasGrantsUnknown()) {
      return;
    }
    if (!confirmedRemoval && this.editRemovedGrantedAliases().length > 0) {
      this.removeAliasesConfirm.set(true);
      return;
    }
    this.removeAliasesConfirm.set(false);
    this.editLoading.set(true);
    this.editError.set('');
    const profile = this.editProfile();
    const payload: UpdateModelPayload = {
      model_id: target.id,
      name: this.editName().trim() || undefined,
      description: this.editDesc().trim() || undefined,
      tags: this.editTags().trim() || undefined,
      aliases: this.parseAliases(this.editAliases()),
      weight_latency: this.editWtLatency() ? Number(this.editWtLatency()) : undefined,
      weight_accuracy: this.editWtAccuracy() ? Number(this.editWtAccuracy()) : undefined,
      weight_cost: this.editWtCost() ? Number(this.editWtCost()) : undefined,
      weight_quality: this.editWtQuality() ? Number(this.editWtQuality()) : undefined,
      profile_ratings: profile,
    };
    // The server moves the staged aliases in the same transaction as the edit.
    const moveAliases = this.stagedMoves(this.editForeignAliases(), this.editAliasMoves());
    if (moveAliases.length > 0) payload.move_aliases = moveAliases;
    const recommended = this.editRecommendedDefault();
    if (recommended !== (target.recommended_default === true)) payload.recommended_default = recommended;
    try {
      await this.modelService.updateModel(payload);
      if (moveAliases.length > 0) {
        // A move also changed the aliases of the models the aliases came from.
        await this.fetchModels();
        this.editTarget.set(null);
        return;
      }
      this.models.update((list) =>
        list.map((m) =>
          m.id === target.id
            ? {
                ...m,
                recommended_default: recommended,
                name: payload.name ?? m.name,
                description: payload.description ?? m.description,
                tags: payload.tags ?? m.tags,
                aliases: payload.aliases ? payload.aliases.join(', ') : m.aliases,
                weight_latency: payload.weight_latency ?? m.weight_latency,
                weight_accuracy: payload.weight_accuracy ?? m.weight_accuracy,
                weight_cost: payload.weight_cost ?? m.weight_cost,
                weight_quality: payload.weight_quality ?? m.weight_quality,
                profile_ratings: profile,
              }
            : recommended && m.recommended_default
              ? { ...m, recommended_default: false }
              : m,
        ),
      );
      this.editTarget.set(null);
    } catch (error) {
      // The edit and its alias moves failed together; the staged moves stay for a retry.
      this.editError.set(badRequestMessage(error) ?? 'Failed to save changes, please try again.');
    } finally {
      this.editLoading.set(false);
    }
  }
}
