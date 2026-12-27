import {
  Component,
  Input,
  Output,
  EventEmitter,
  computed,
  inject,
  signal,
  ChangeDetectionStrategy,
} from '@angular/core';
import { TeamApiKey, TeamDetail, CreateApiKeyPayload } from '../../../../shared/models/team.model';
import { TeamManagementService } from '../../../../core/services/team-management.service';
import { DataTableComponent } from '../../../../shared/components/data-table/data-table';
import { ApiKeyModalComponent } from '../../api-key-modal/api-key-modal';
import { ModalFormComponent } from '../../../../shared/components/modal/modal-form/modal-form';
import { ModalConfirmComponent } from '../../../../shared/components/modal/modal-confirm/modal-confirm';
import { FormsModule } from '@angular/forms';
import { ErrorMessageComponent } from '../../../../shared/components/error-message/error-message';
import { KeyPermissionExpansion } from '../key-permission-expansion';
import { isInteractiveClick } from '../../../../shared/utils/interactive-click';
import {
  DEFAULT_KEY_ENVIRONMENT,
  KEY_ENVIRONMENT_NAME_MAX_LENGTH,
  KEY_ENVIRONMENT_OPTIONS,
  keyEnvironmentLabel,
  keyEnvironmentOf,
} from '../key-environment';

const MICRO = 100_000_000;

@Component({
  selector: 'app-app-keys-tab',
  standalone: true,
  imports: [
    DataTableComponent,
    ApiKeyModalComponent,
    ModalFormComponent,
    ModalConfirmComponent,
    FormsModule,
    ErrorMessageComponent,
  ],
  templateUrl: './app-keys-tab.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './app-keys-tab.scss',
})
export class AppKeysTabComponent {
  private apiKeysSignal = signal<TeamApiKey[]>([]);

  /** Signal-backed so `appKeys` — and the `orderedKeys` derived from it —
   *  recompute when the parent replaces the list after a create or delete. */
  @Input() set apiKeys(value: TeamApiKey[]) {
    this.apiKeysSignal.set(value ?? []);
  }

  @Input() canEdit = false;
  @Input() team: TeamDetail | null = null;

  private _teamId!: number;

  @Input() set teamId(value: number) {
    this._teamId = value;
  }

  get teamId(): number {
    return this._teamId;
  }

  private svc = inject(TeamManagementService);

  appKeys = computed(() => this.apiKeysSignal().filter((k) => k.key_type !== 'developer'));

  @Output() refresh = new EventEmitter<void>();

  /** Column track sizes for the key table. */
  readonly gridCols = '40px 1fr 150px 160px 90px 90px 90px 90px 72px';

  /** Application keys by environment type (production first), then by name. */
  orderedKeys = computed(() => {
    const rank = (k: TeamApiKey) =>
      KEY_ENVIRONMENT_OPTIONS.findIndex((o) => o.value === keyEnvironmentOf(k));
    return [...this.appKeys()].sort(
      (a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name) || a.id - b.id,
    );
  });

  // ── Create dialog ──────────────────────────────────────────────────────────
  createOpen = signal(false);
  createLoading = signal(false);
  createError = signal('');
  readonly environmentOptions = KEY_ENVIRONMENT_OPTIONS;
  readonly environmentNameMaxLength = KEY_ENVIRONMENT_NAME_MAX_LENGTH;
  readonly environmentTypeLabel = (key: TeamApiKey): string => keyEnvironmentLabel(keyEnvironmentOf(key));
  cEnv = signal('');
  cEnvType = signal<string>(DEFAULT_KEY_ENVIRONMENT);
  cBudget = signal('');
  cCloudRpm = signal('');
  cCloudTpm = signal('');
  cLocalRpm = signal('');
  cLocalTpm = signal('');

  selectedKey = signal<TeamApiKey | null>(null);
  modalOpen = signal(false);

  openModal(key: TeamApiKey): void {
    this.selectedKey.set(key);
    this.modalOpen.set(true);
  }

  private readonly MICRO = 100_000_000;

  defaultBudgetPlaceholder = computed(() => {
    const mc = this.team?.default_monthly_budget_micro_cents;
    return mc ? `Default: $${(mc / this.MICRO).toFixed(2)}` : 'Unlimited';
  });

  private parseMc(s: string): number | null {
    const v = Number.parseFloat(s.trim().replace(',', '.'));
    return Number.isNaN(v) || v < 0 ? null : Math.round(v * this.MICRO);
  }

  private parseLimit(s: string): number | null {
    const v = Number.parseInt(s.trim(), 10);
    return Number.isNaN(v) || v <= 0 ? null : v;
  }

  resetCreate(): void {
    this.cEnv.set('');
    this.cEnvType.set(DEFAULT_KEY_ENVIRONMENT);
    this.cBudget.set('');
    this.cCloudRpm.set('');
    this.cCloudTpm.set('');
    this.cLocalRpm.set('');
    this.cLocalTpm.set('');
    this.createError.set('');
  }

  async submitCreate(): Promise<void> {
    const env = this.cEnv().trim();
    if (this.createLoading()) return;
    this.createLoading.set(true);
    this.createError.set('');

    const payload: CreateApiKeyPayload = {
      // An empty environment name is generated from the type by the server, which also names the key.
      ...(env ? { name: `${this.team?.name ?? 'team'}-${env}` } : {}),
      key_type: 'application',
      environment: env,
      environment_type: this.cEnvType(),
      log: 'BILLING',
      settings: {
        budget_limit_micro_cents: this.parseMc(this.cBudget()),
        cloud_rpm_limit: this.parseLimit(this.cCloudRpm()),
        cloud_tpm_limit: this.parseLimit(this.cCloudTpm()),
        local_rpm_limit: this.parseLimit(this.cLocalRpm()),
        local_tpm_limit: this.parseLimit(this.cLocalTpm()),
      },
    };

    try {
      const { id, key_value, name, environment } = await this.svc.createApiKey(this.teamId, payload);
      this.createOpen.set(false);
      this.resetCreate();
      this.openModal({
        id,
        key_value,
        name,
        key_type: payload.key_type,
        environment,
        environment_type: payload.environment_type,
        log: payload.log,
        monthly_budget_micro_cents: payload.settings.budget_limit_micro_cents,
        cloud_rpm_limit: payload.settings.cloud_rpm_limit,
        cloud_tpm_limit: payload.settings.cloud_tpm_limit,
        local_rpm_limit: payload.settings.local_rpm_limit,
        local_tpm_limit: payload.settings.local_tpm_limit,
      });
      this.refresh.emit();
    } catch (err: any) {
      const msg =
        err?.error?.detail || err?.error?.message || 'Failed to create application key.';
      this.createError.set(msg);
    } finally {
      this.createLoading.set(false);
    }
  }

  // ── Delete dialog ──────────────────────────────────────────────────────────
  pendingDeleteKey = signal<TeamApiKey | null>(null);
  deleteLoading = signal(false);
  deleteError = signal('');

  async submitDelete(): Promise<void> {
    const key = this.pendingDeleteKey();
    if (!key || this.deleteLoading()) return;
    this.deleteLoading.set(true);
    this.deleteError.set('');

    try {
      await this.svc.deleteApiKey(key.id);
      this.pendingDeleteKey.set(null);
      this.refresh.emit();
    } catch {
      this.deleteError.set('Failed to delete key, please try again.');
    } finally {
      this.deleteLoading.set(false);
    }
  }

  // ── Expand state ──────────────────────────────────────────────────────────
  readonly keyPermissions = new KeyPermissionExpansion(this.svc);

  onRowClick(event: Event, key: TeamApiKey): void {
    if (isInteractiveClick(event)) return;
    this.keyPermissions.toggleExpand(key);
  }

  // ── Effective values (key override → team default → null) ─────────────────
  effectiveBudget(key: TeamApiKey): number | null {
    const sv = key.settings?.budget_limit_micro_cents;
    if (sv != null && sv >= 0) return sv;
    const kv = key.monthly_budget_micro_cents;
    if (kv != null && kv >= 0) return kv;
    return this.team?.default_monthly_budget_micro_cents ?? null;
  }

  // ── Budget usage (current month spend vs. effective limit) ─────────────────
  budgetUsed(key: TeamApiKey): number {
    return key.used_micro_cents ?? 0;
  }

  hasBudgetLimit(key: TeamApiKey): boolean {
    const limit = this.effectiveBudget(key);
    return limit != null && limit >= 0;
  }

  budgetPct(key: TeamApiKey): number {
    const limit = this.effectiveBudget(key);
    if (limit == null || limit <= 0) return 0;
    return Math.min((this.budgetUsed(key) / limit) * 100, 100);
  }

  budgetBarColor(key: TeamApiKey): string {
    return this.budgetPct(key) >= 90
      ? 'rgb(var(--color-error))'
      : 'rgb(var(--color-primary-500))';
  }

  effectiveCloudRpm(key: TeamApiKey): number | null {
    const v = key.settings?.cloud_rpm_limit ?? key.cloud_rpm_limit;
    if (v != null && v > 0) return v;
    return this.team?.default_cloud_rpm_limit ?? null;
  }

  effectiveCloudTpm(key: TeamApiKey): number | null {
    const v = key.settings?.cloud_tpm_limit ?? key.cloud_tpm_limit;
    if (v != null && v > 0) return v;
    return this.team?.default_cloud_tpm_limit ?? null;
  }

  effectiveLocalRpm(key: TeamApiKey): number | null {
    const v = key.settings?.local_rpm_limit ?? key.local_rpm_limit;
    if (v != null && v > 0) return v;
    return this.team?.default_local_rpm_limit ?? null;
  }

  effectiveLocalTpm(key: TeamApiKey): number | null {
    const v = key.settings?.local_tpm_limit ?? key.local_tpm_limit;
    if (v != null && v > 0) return v;
    return this.team?.default_local_tpm_limit ?? null;
  }

  // ── Formatting ────────────────────────────────────────────────────────────
  formatLimit(v: number | null): string {
    if (v === null || v === undefined || v < 0) return '∞';
    if (v >= 1000) return `${(v / 1000).toFixed(0)}k`;
    return `${v}`;
  }

  formatBudget(mc: number | null): string {
    if (mc === null || mc === undefined || mc < 0) return '∞';
    return new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' }).format(
      mc / MICRO,
    );
  }
}
