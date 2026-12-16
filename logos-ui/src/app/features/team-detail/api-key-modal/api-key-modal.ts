import {
  Component,
  Input,
  Output,
  EventEmitter,
  OnChanges,
  SimpleChanges,
  inject,
  signal,
  computed,
  ChangeDetectionStrategy,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import { ModalFormComponent } from '../../../shared/components/modal/modal-form/modal-form';
import { TeamApiKey, TeamDetail, ApiKeyUpdatePayload } from '../../../shared/models/team.model';
import {
  AliasCatalogEntry,
  PermissionCatalogProvider,
  TeamManagementService,
} from '../../../core/services/team-management.service';
import { SearchInputComponent } from '../../../shared/components/search-input/search-input';
import { ErrorMessageComponent } from '../../../shared/components/error-message/error-message';
import {
  KeySlo,
  SLO_OPTIONS,
  SLO_PRIORITY,
  INHERITED_SLO_HINT,
  effectiveSlo,
  isUnsetPriority,
  sloHint,
  sloLabel,
  sloOfPriority,
} from '../tabs/key-slo';
import { CopyButton } from '../../../shared/components/copy-button/copy-button';

const MICRO = 100_000_000;

function mcToDollars(mc: number | null | undefined): string {
  if (mc == null || mc < 0) return '';
  return (mc / MICRO).toFixed(2);
}

function dollarsToMc(s: string): number | null {
  const v = Number.parseFloat(s.trim().replace(',', '.'));
  return Number.isNaN(v) || v < 0 ? null : Math.round(v * MICRO);
}

function intOrMinus1(s: string): number {
  const v = Number.parseInt(s.trim(), 10);
  return Number.isNaN(v) || v <= 0 ? -1 : v;
}

@Component({
  selector: 'app-api-key-modal',
  standalone: true,
  imports: [CopyButton, FormsModule, ModalFormComponent, SearchInputComponent, ErrorMessageComponent],
  templateUrl: './api-key-modal.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './api-key-modal.scss',
})
export class ApiKeyModalComponent implements OnChanges {
  @Input() visible = false;
  @Input() key: TeamApiKey | null = null;
  @Input() teamId!: number;
  @Input() canEdit = false;
  @Input() team: TeamDetail | null = null;

  @Output() closed = new EventEmitter<void>();
  @Output() saved = new EventEmitter<void>();

  private svc = inject(TeamManagementService);

  // ── form ─────────────────────────────────────────────────────────────────
  fBudget = signal('');
  fCloudRpm = signal('');
  fCloudTpm = signal('');
  fLocalRpm = signal('');
  fLocalTpm = signal('');
  fEnv = signal('');
  /**
   * Selected SLO, or `''` when the key still inherits team/policy priority.
   * Keeping inherited as a distinct empty value means picking any of the three
   * real tiers — including the one that matches the effective inherited tier —
   * is a real change that can pin the key.
   */
  fSlo = signal<KeySlo | ''>('');
  /** The selection when the dialog opened. Unset stays `''` so a budget-only
   *  save does not convert an inherited priority into an explicit one. */
  private initialSlo: KeySlo | '' = '';
  /** Effective inherited tier for the placeholder label (team → default). */
  inheritedEffectiveSlo = signal<KeySlo>(sloOfPriority(0));
  fLog = signal<'BILLING' | 'FULL'>('BILLING');
  fCustom = signal(false);

  // ── data ──────────────────────────────────────────────────────────────────
  allProviders = signal<PermissionCatalogProvider[]>([]);
  allLocalProviders = signal(false);
  syncedProviders = signal<Set<number>>(new Set());
  permsFailed = signal(false);
  private loadVersion = 0;
  readonly effectiveProviders = computed(() => {
    const ids = new Set(this.selectedProviderIds());
    if (this.allLocalProviders()) {
      for (const p of this.allProviders()) if (p.shared_local) ids.add(p.id);
    }
    return ids;
  });
  providerModelMap = signal<Record<string, number[]>>({});
  allModels = signal<{ id: number; name: string }[]>([]);

  selectedProviderIds = signal<Set<number>>(new Set());
  selectedModelIds = signal<Set<number>>(new Set());
  teamProviderIds = signal<Set<number>>(new Set());
  teamModelIds = signal<Set<number>>(new Set());
  teamAliasIds = signal<Set<number>>(new Set());

  /** Aliases the key can be granted; a grant follows the alias to its current model. */
  allAliases = signal<AliasCatalogEntry[]>([]);
  selectedAliasIds = signal<Set<number>>(new Set());
  /** Alias grants stored for the key when the dialog opened, to save only the difference. */
  private initialAliasIds = new Set<number>();
  /** True when the stored alias grants must be read again before the next save. */
  private aliasBaselineStale = false;
  aliasSearch = signal('');

  filteredAliases = computed(() => {
    const q = this.aliasSearch().toLowerCase();
    return this.allAliases().filter(
      (a) => a.alias.toLowerCase().includes(q) || a.model_name.toLowerCase().includes(q),
    );
  });

  modelSearch = signal('');
  providerSearch = signal('');
  permsLoading = signal(false);

  filteredProviders = computed(() => {
    const q = this.providerSearch().toLowerCase();
    return this.allProviders().filter((p) => p.name.toLowerCase().includes(q));
  });

  filteredModels = computed(() => {
    const q = this.modelSearch().toLowerCase();
    const activeProviders = this.fCustom() ? this.effectiveProviders() : this.teamProviderIds();
    const allowedModelIds = new Set<number>();
    for (const pid of activeProviders) {
      (this.providerModelMap()[pid] ?? []).forEach((mid) => allowedModelIds.add(mid));
    }
    return this.allModels().filter(
      (m) => allowedModelIds.has(m.id) && m.name.toLowerCase().includes(q),
    );
  });

  // ── save / copy / rotate ─────────────────────────────────────────────────
  saveLoading = signal(false);
  saveError = signal('');
  rotateConfirm = signal(false);
  rotateLoading = signal(false);
  rotateError = signal('');

  effectiveKeyValue(): string | null {
    return this.key?.key_value ?? null;
  }

  ngOnChanges(changes: SimpleChanges): void {
    if (this.visible && this.key && (changes['visible'] || changes['key'])) {
      this.initForm(this.key);
      void this.loadPermissions(this.key.id);
    }
  }

  private initForm(key: TeamApiKey): void {
    const s = key.settings ?? {};
    this.fBudget.set(mcToDollars(s.budget_limit_micro_cents));
    this.fCloudRpm.set(s.cloud_rpm_limit && s.cloud_rpm_limit > 0 ? String(s.cloud_rpm_limit) : '');
    this.fCloudTpm.set(s.cloud_tpm_limit && s.cloud_tpm_limit > 0 ? String(s.cloud_tpm_limit) : '');
    this.fLocalRpm.set(s.local_rpm_limit && s.local_rpm_limit > 0 ? String(s.local_rpm_limit) : '');
    this.fLocalTpm.set(s.local_tpm_limit && s.local_tpm_limit > 0 ? String(s.local_tpm_limit) : '');
    this.fEnv.set(key.environment ?? '');
    this.inheritedEffectiveSlo.set(effectiveSlo(0, this.team?.priority));
    if (isUnsetPriority(key.default_priority)) {
      this.initialSlo = '';
      this.fSlo.set('');
    } else {
      this.initialSlo = sloOfPriority(key.default_priority);
      this.fSlo.set(this.initialSlo);
    }
    this.fLog.set(key.log ?? 'BILLING');
    this.fCustom.set(!!key.use_custom_permissions);
    this.saveError.set('');
    this.rotateConfirm.set(false);
    this.rotateError.set('');
  }

  private async loadPermissions(keyId: number): Promise<void> {
    const version = ++this.loadVersion;
    this.permsLoading.set(true);
    this.permsFailed.set(false);
    this.syncedProviders.set(new Set());
    this.allLocalProviders.set(false);
    this.providerSearch.set('');
    this.modelSearch.set('');
    this.allProviders.set([]);
    this.allModels.set([]);
    this.providerModelMap.set({});
    this.selectedProviderIds.set(new Set());
    this.selectedModelIds.set(new Set());
    this.teamProviderIds.set(new Set());
    this.teamModelIds.set(new Set());
    this.teamAliasIds.set(new Set());
    this.allAliases.set([]);
    this.selectedAliasIds.set(new Set());
    this.initialAliasIds = new Set();
    this.aliasBaselineStale = false;
    this.aliasSearch.set('');

    try {
      const [catalog, permissions, teamProviderIds, teamModelIds, aliases, keyAliasIds, teamAliasIds] =
        await Promise.all([
          this.svc.getApiKeyPermissionCatalog(keyId),
          this.svc.getCustomKeyPermissions(keyId),
          this.svc.getTeamProviderPermissions(this.teamId, true),
          this.svc.getTeamModelPermissions(this.teamId),
          this.svc.getApiKeyAliasCatalog(keyId),
          this.svc.getApiKeyAliasPermissions(keyId),
          this.svc.getTeamAliasPermissions(this.teamId),
        ]);

      if (version !== this.loadVersion) return;
      this.allAliases.set(aliases);
      this.initialAliasIds = new Set(keyAliasIds);
      this.selectedAliasIds.set(new Set(keyAliasIds));
      this.teamAliasIds.set(new Set(teamAliasIds));

      this.allProviders.set(catalog);
      this.selectedProviderIds.set(new Set(permissions.provider_ids));
      this.selectedModelIds.set(new Set(permissions.model_ids));
      this.allLocalProviders.set(permissions.all_local_providers);
      this.syncedProviders.set(new Set(permissions.all_synced_model_provider_ids));
      this.teamProviderIds.set(new Set(teamProviderIds));
      this.teamModelIds.set(new Set(teamModelIds));

      // The catalog lists every provider with its models, not only the ones
      // the team or the signed-in user can use: custom permissions may go
      // beyond the team permissions.
      const map: Record<string, number[]> = {};
      const modelById = new Map<number, string>();
      for (const p of catalog) {
        map[p.id] = p.models.map((m) => m.model_id);
        for (const m of p.models) {
          if (!modelById.has(m.model_id)) modelById.set(m.model_id, m.model_name);
        }
      }
      this.providerModelMap.set(map);
      this.allModels.set([...modelById.entries()].map(([id, name]) => ({ id, name })));
    } catch {
      if (version === this.loadVersion) this.permsFailed.set(true);
    } finally {
      if (version === this.loadVersion) this.permsLoading.set(false);
    }
  }

  toggleModel(id: number): void {
    const s = new Set(this.selectedModelIds());
    s.has(id) ? s.delete(id) : s.add(id);
    this.selectedModelIds.set(s);
  }

  toggleProvider(id: number): void {
    const s = new Set(this.selectedProviderIds());
    s.has(id) ? s.delete(id) : s.add(id);
    this.selectedProviderIds.set(s);
    if (!s.has(id) && this.syncedProviders().has(id)) this.toggleSyncedModels(id);
  }

  toggleSyncedModels(id: number): void {
    const ids = new Set(this.syncedProviders());
    ids.has(id) ? ids.delete(id) : ids.add(id);
    this.syncedProviders.set(ids);
  }

  toggleAlias(entry: AliasCatalogEntry): void {
    if (!this.canToggleAlias(entry)) return;
    const s = new Set(this.selectedAliasIds());
    s.has(entry.alias_id) ? s.delete(entry.alias_id) : s.add(entry.alias_id);
    this.selectedAliasIds.set(s);
  }

  isAliasSelected(id: number): boolean {
    return this.selectedAliasIds().has(id);
  }

  /** An alias whose model is outside the team's privacy scope can only be removed. */
  canToggleAlias(entry: AliasCatalogEntry): boolean {
    return entry.in_scope || this.isAliasSelected(entry.alias_id);
  }

  isModelSelected(id: number): boolean {
    return this.selectedModelIds().has(id);
  }
  isProviderSelected(id: number): boolean {
    return this.effectiveProviders().has(id);
  }


  maskedKey(): string {
    const v = this.effectiveKeyValue();
    if (!v) return '••••••••••••••••••••';
    return `${v.substring(0, 14)}••••••••••••••`;
  }

  requestRotate(): void {
    this.rotateError.set('');
    this.rotateConfirm.set(true);
  }

  cancelRotate(): void {
    this.rotateConfirm.set(false);
    this.rotateError.set('');
  }

  async confirmRotate(): Promise<void> {
    const key = this.key;
    if (!key || this.rotateLoading()) return;
    this.rotateLoading.set(true);
    this.rotateError.set('');
    try {
      const res = await this.svc.rotateApiKey(key.id);
      // Update the shared key object in place so a reopened modal shows the
      // rotated value instead of the pre-rotation one from the parent's
      // cached list. The object is the same reference held by the team-detail
      // apiKeys signal and the tab that opened this modal (no refetch happens
      // in between), so both keep displaying the new key.
      if (res.api_key) key.key_value = res.api_key;
      this.rotateConfirm.set(false);
    } catch {
      this.rotateError.set('Failed to rotate key, please try again.');
    } finally {
      this.rotateLoading.set(false);
    }
  }

  /**
   * Writes the difference between the selected and the stored alias grants.
   * All writes settle before the method returns. The baseline takes every
   * write that succeeded; after a failure it is read again from the server,
   * so a retry compares against the stored grants. If that read also fails,
   * the next save reads the stored grants before it computes the difference.
   */
  private async saveAliasGrants(keyId: number): Promise<void> {
    if (this.aliasBaselineStale) {
      this.initialAliasIds = new Set(await this.svc.getApiKeyAliasPermissions(keyId));
      this.aliasBaselineStale = false;
    }
    const selected = this.selectedAliasIds();
    const changes: { id: number; enabled: boolean }[] = [];
    for (const id of selected) {
      if (!this.initialAliasIds.has(id)) changes.push({ id, enabled: true });
    }
    for (const id of this.initialAliasIds) {
      if (!selected.has(id)) changes.push({ id, enabled: false });
    }
    const results = await Promise.allSettled(
      changes.map((change) => this.svc.setApiKeyAliasGrant(keyId, change.id, change.enabled)),
    );
    const baseline = new Set(this.initialAliasIds);
    results.forEach((result, i) => {
      if (result.status !== 'fulfilled') return;
      if (changes[i].enabled) baseline.add(changes[i].id);
      else baseline.delete(changes[i].id);
    });
    this.initialAliasIds = baseline;
    if (results.some((result) => result.status === 'rejected')) {
      try {
        this.initialAliasIds = new Set(await this.svc.getApiKeyAliasPermissions(keyId));
      } catch {
        this.aliasBaselineStale = true;
      }
      throw new Error('Not every alias grant was saved.');
    }
  }

  formatDollars(mc: number | null | undefined): string {
    if (mc == null) return '-';
    if (mc < 0) return 'Unlimited';
    return new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' }).format(
      mc / MICRO,
    );
  }

  formatLimit(v: number | null | undefined): string {
    if (v == null || v < 0) return '∞';
    if (v >= 1000) return `${(v / 1000).toFixed(0)}k`;
    return `${v}`;
  }

  formatUsed(mc: number | undefined): string {
    if (!mc) return '$0.00';
    return new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' }).format(
      mc / MICRO,
    );
  }

  readonly sloOptions = SLO_OPTIONS;
  readonly sloLabel = sloLabel;
  readonly inheritedSloHint = INHERITED_SLO_HINT;

  sloFieldHint(): string {
    const slo = this.fSlo();
    return slo === '' ? INHERITED_SLO_HINT : sloHint(slo);
  }

  /**
   * Developer keys historically used priority `0` for team/policy inheritance
   * (and changelog `039` left many of them at legacy `1`). The SLO select only
   * offers the three tiers, so owners need a separate action to write `0` again
   * after pinning — application keys keep an explicit SLO once chosen.
   */
  canResetDeveloperSlo(): boolean {
    return this.key?.key_type === 'developer' && this.fSlo() !== '';
  }

  resetDeveloperSloToInherited(): void {
    if (!this.canResetDeveloperSlo() || this.saveLoading()) return;
    this.fSlo.set('');
  }

  dollarsToMc = dollarsToMc;

  get dialogHeader(): string {
    return this.key?.key_type === 'developer' ? 'Developer Key Settings' : 'Service Key Settings';
  }

  close(): void {
    if (this.saveLoading()) return;
    this.closed.emit();
  }

  readonly saveDisabled = computed(() => this.saveLoading()
    || (this.fCustom() && (this.permsLoading() || this.permsFailed())));

  async save(): Promise<void> {
    const key = this.key;
    if (!key || this.saveDisabled()) return;

    this.saveLoading.set(true);
    this.saveError.set('');

    const payload: ApiKeyUpdatePayload = {
      environment: key.key_type === 'developer' ? '' : this.fEnv().trim(),
      log: this.fLog(),
      use_custom_permissions: this.fCustom(),
      budget_limit_micro_cents: this.fBudget().trim() ? (dollarsToMc(this.fBudget()) ?? -1) : -1,
      cloud_rpm_limit: intOrMinus1(this.fCloudRpm()),
      cloud_tpm_limit: intOrMinus1(this.fCloudTpm()),
      local_rpm_limit: intOrMinus1(this.fLocalRpm()),
      local_tpm_limit: intOrMinus1(this.fLocalTpm()),
    };

    const selectedSlo = this.fSlo();
    if (selectedSlo !== this.initialSlo) {
      if (selectedSlo === '') {
        // Developer-key reset-to-inherited (see canResetDeveloperSlo). Application
        // keys cannot reach '' from an explicit tier through the UI.
        payload.default_priority = 0;
      } else {
        payload.default_priority = SLO_PRIORITY[selectedSlo];
      }
    }

    try {
      if (this.fCustom()) {
        // Prepare the grants before activating a previously inherited key.
        await this.svc.setCustomKeyPermissions(key.id, {
          provider_ids: [...this.selectedProviderIds()],
          model_ids: [...this.selectedModelIds()],
          all_local_providers: this.allLocalProviders(),
          all_synced_model_provider_ids: [...this.syncedProviders()],
        });
      }
      await this.svc.updateApiKey(key.id, payload);
      // Alias grants exist only per key with custom permissions, so they are
      // saved after the key switched to custom permissions above.
      if (this.fCustom()) await this.saveAliasGrants(key.id);
      this.saved.emit();
      this.closed.emit();
    } catch {
      this.saveError.set('Failed to save, please try again.');
    } finally {
      this.saveLoading.set(false);
    }
  }
}
