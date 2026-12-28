import {
  Component,
  Input,
  Output,
  EventEmitter,
  signal,
  computed,
  inject,
  OnChanges,
  SimpleChanges,
  ChangeDetectionStrategy,
} from '@angular/core';
import { NgTemplateOutlet } from '@angular/common';
import { FormsModule } from '@angular/forms';
import { ModalConfirmComponent } from '../../../../shared/components/modal/modal-confirm/modal-confirm';
import { TeamManagementService } from '../../../../core/services/team-management.service';
import {
  TEAM_PRIVACY_DETAIL,
  TEAM_PRIVACY_OPTIONS,
  TeamPrivacy,
  ProviderItem,
  TeamDetail,
  TeamLimitsPayload,
  TeamProviderBudget,
} from '../../../../shared/models/team.model';
import { ErrorMessageComponent } from '../../../../shared/components/error-message/error-message';
import { errorDetail } from '../../../../shared/utils/error-detail';
import { budgetAmount, formatBudget, parseBudgetAmount } from '../budget';

type LimitSection = 'team' | 'defaults';
type SaveState = 'idle' | 'saving' | 'saved' | 'error';

class BudgetDraft {
  readonly amount = signal('');
  readonly unlimited = signal(false);
  readonly value = computed(() => this.unlimited() ? null : parseBudgetAmount(this.amount()));

  reset(limit: number | null): void {
    this.amount.set(budgetAmount(limit));
    this.unlimited.set(limit == null);
  }
}

function strToIntOrNull(s: string): number | null {
  const v = Number.parseInt(s.trim(), 10);
  return Number.isNaN(v) ? null : v;
}

@Component({
  selector: 'app-settings-tab',
  standalone: true,
  imports: [FormsModule, NgTemplateOutlet, ModalConfirmComponent, ErrorMessageComponent],
  templateUrl: './settings-tab.html',
  changeDetection: ChangeDetectionStrategy.Eager,
  styleUrl: './settings-tab.scss',
})
export class SettingsTabComponent implements OnChanges {
  @Input() team!: TeamDetail;
  @Input() teamId!: number;
  @Input() canEdit = false;
  @Input() canManagePrivacy = false;
  @Output() refresh = new EventEmitter<void>();
  @Output() teamDeleted = new EventEmitter<void>();
  @Output() settingsSaved = new EventEmitter<Partial<TeamDetail>>();

  private teamService = inject(TeamManagementService);

  readonly teamBudget = new BudgetDraft();
  readonly defaultBudget = new BudgetDraft();
  cloudRpm = signal('');
  cloudTpm = signal('');
  localRpm = signal('');
  localTpm = signal('');
  showOnPublicStats = signal(false);
  publicCategory = signal('');
  /** Categories other teams already use, so the same label is spelled the same way. */
  publicCategoryOptions = signal<string[]>([]);
  private publicCategoriesRequested = false;
  publicCategoriesLoading = signal(false);
  publicCategoriesError = signal('');
  newPublicCategory = signal('');
  publicStatsLoading = signal(false);
  publicStatsError = signal('');
  publicStatsSuccess = signal(false);
  private savedPublicStats = { show: false, category: '' };

  providerBudgets = signal<TeamProviderBudget[]>([]);
  cloudProviders = signal<ProviderItem[]>([]);
  newProviderId = signal('');
  readonly newProviderBudget = new BudgetDraft();
  providerBudgetLoading = signal(false);
  providerBudgetError = signal('');

  readonly saveState = {
    team: signal<SaveState>('idle'),
    defaults: signal<SaveState>('idle'),
  };

  deleteOpen = signal(false);
  deleteLoading = signal(false);
  deleteError = signal(false);

  readonly privacyOptions = TEAM_PRIVACY_OPTIONS;
  readonly privacyDetail = TEAM_PRIVACY_DETAIL;
  privacy = signal<TeamPrivacy>('LOCAL');
  privacySaving = signal(false);
  privacyError = signal('');

  ngOnChanges(changes: SimpleChanges): void {
    if (this.team && changes['team']) this.resetForm(changes['team']?.previousValue);
    if (this.teamId && changes['teamId']) void this.loadProviderBudgets();
    if (this.canEdit && !this.publicCategoriesRequested) {
      this.publicCategoriesRequested = true;
      void this.fetchPublicCategories();
    }
  }

  private resetForm(previous?: TeamDetail): void {
    if (previous?.id !== this.team.id) previous = undefined;
    if (!previous || previous.team_monthly_budget_micro_cents !== this.team.team_monthly_budget_micro_cents) {
      this.teamBudget.reset(this.team.team_monthly_budget_micro_cents);
    }
    if (!previous || previous.default_monthly_budget_micro_cents !== this.team.default_monthly_budget_micro_cents) {
      this.defaultBudget.reset(this.team.default_monthly_budget_micro_cents);
    }
    if (!previous || previous.default_cloud_rpm_limit !== this.team.default_cloud_rpm_limit) {
      this.cloudRpm.set(this.team.default_cloud_rpm_limit?.toString() ?? '');
    }
    if (!previous || previous.default_cloud_tpm_limit !== this.team.default_cloud_tpm_limit) {
      this.cloudTpm.set(this.team.default_cloud_tpm_limit?.toString() ?? '');
    }
    if (!previous || previous.default_local_rpm_limit !== this.team.default_local_rpm_limit) {
      this.localRpm.set(this.team.default_local_rpm_limit?.toString() ?? '');
    }
    if (!previous || previous.default_local_tpm_limit !== this.team.default_local_tpm_limit) {
      this.localTpm.set(this.team.default_local_tpm_limit?.toString() ?? '');
    }
    if (!previous || previous.privacy_scope !== this.team.privacy_scope) {
      this.privacy.set(this.team.privacy_scope);
    }
    if (!previous || previous.show_on_public_stats !== this.team.show_on_public_stats) {
      this.showOnPublicStats.set(!!this.team.show_on_public_stats);
    }
    if (!previous || previous.public_category !== this.team.public_category) {
      this.publicCategory.set(this.team.public_category ?? '');
    }
    this.savedPublicStats = { show: !!this.team.show_on_public_stats, category: this.team.public_category ?? '' };
  }

  /** Load the full catalog before offering category selection or creation. */
  async fetchPublicCategories(): Promise<void> {
    this.publicCategoriesLoading.set(true);
    this.publicCategoriesError.set('');
    try {
      this.publicCategoryOptions.set(await this.teamService.getPublicCategories());
    } catch {
      this.publicCategoriesError.set('Failed to load categories. Please retry.');
    } finally {
      this.publicCategoriesLoading.set(false);
    }
  }

  selectablePublicCategories(): string[] {
    return [...new Set([...this.publicCategoryOptions(), this.publicCategory()].filter(Boolean))]
      .sort((left, right) => left.localeCompare(right));
  }

  canCreatePublicCategory(): boolean {
    const category = this.newPublicCategory().trim();
    return this.canEdit && !this.publicStatsLoading() && !this.publicCategoriesLoading()
      && !this.publicCategoriesError() && category.length > 0 && category.length <= 64
      && !this.selectablePublicCategories().some((existing) => existing.toLowerCase() === category.toLowerCase());
  }

  createPublicCategory(): void {
    if (!this.canCreatePublicCategory()) return;
    const category = this.newPublicCategory().trim();
    this.publicCategoryOptions.update((options) => [...options, category]);
    this.publicCategory.set(category);
    this.newPublicCategory.set('');
    this.publicStatsSuccess.set(false);
  }

  publicStatsChanged(): boolean {
    return this.showOnPublicStats() !== this.savedPublicStats.show
      || this.publicCategory() !== this.savedPublicStats.category;
  }

  async savePublicStats(): Promise<void> {
    if (!this.canEdit || this.publicStatsLoading() || !this.publicStatsChanged()) return;
    const payload = {
      show_on_public_stats: this.showOnPublicStats(),
      public_category: this.publicCategory(),
    };
    this.publicStatsLoading.set(true);
    this.publicStatsError.set('');
    this.publicStatsSuccess.set(false);
    try {
      await this.teamService.updateTeamLimits(this.teamId, payload);
      this.savedPublicStats = { show: payload.show_on_public_stats, category: payload.public_category };
      this.publicStatsSuccess.set(true);
      // Update the parent model without unmounting the tab or clearing budget drafts.
      this.settingsSaved.emit({ ...payload, public_category: payload.public_category || null });
    } catch (err) {
      this.publicStatsError.set(errorDetail(err) ?? 'Failed to save public stats settings. Please try again.');
    } finally {
      this.publicStatsLoading.set(false);
    }
  }

  async savePrivacy(): Promise<void> {
    if (!this.canManagePrivacy || this.privacySaving() || this.privacy() === this.team.privacy_scope) return;
    this.privacySaving.set(true);
    this.privacyError.set('');
    try {
      await this.teamService.updateTeamPrivacy(this.teamId, this.privacy());
      this.refresh.emit();
    } catch (err) {
      this.privacyError.set(errorDetail(err) ?? 'Could not save team privacy.');
    } finally {
      this.privacySaving.set(false);
    }
  }

  private async loadProviderBudgets(): Promise<void> {
    this.providerBudgetError.set('');
    try {
      const [budgets, providers] = await Promise.all([
        this.teamService.getTeamProviderBudgets(this.teamId),
        this.teamService.getAllProviders(),
      ]);
      this.providerBudgets.set(budgets);
      this.cloudProviders.set(providers.filter((p) => p.provider_type === 'cloud'));
    } catch {
      this.providerBudgetError.set('Failed to load sponsored provider budgets.');
    }
  }

  availableCloudProviders(): ProviderItem[] {
    const taken = new Set(this.providerBudgets().map((b) => b.provider_id));
    return this.cloudProviders().filter((p) => !taken.has(p.id));
  }

  budgetLabel(mc: number | null): string {
    return mc == null ? 'Unlimited' : formatBudget(mc);
  }

  async addProviderBudget(): Promise<void> {
    if (this.providerBudgetLoading() || !this.canEdit) return;
    const providerId = Number.parseInt(this.newProviderId(), 10);
    if (Number.isNaN(providerId)) {
      this.providerBudgetError.set('Select a cloud provider.');
      return;
    }
    const cap = this.newProviderBudget.value();
    if (cap === undefined) {
      this.providerBudgetError.set(
        'Enter a non-negative dollar amount or select Unlimited.',
      );
      return;
    }
    this.providerBudgetLoading.set(true);
    this.providerBudgetError.set('');
    try {
      await this.teamService.upsertTeamProviderBudget(this.teamId, providerId, cap);
      this.newProviderId.set('');
      this.newProviderBudget.amount.set('');
      this.newProviderBudget.unlimited.set(false);
      await this.loadProviderBudgets();
    } catch {
      this.providerBudgetError.set('Failed to save provider budget.');
    } finally {
      this.providerBudgetLoading.set(false);
    }
  }

  async removeProviderBudget(providerId: number): Promise<void> {
    if (this.providerBudgetLoading() || !this.canEdit) return;
    this.providerBudgetLoading.set(true);
    this.providerBudgetError.set('');
    try {
      await this.teamService.deleteTeamProviderBudget(this.teamId, providerId);
      await this.loadProviderBudgets();
    } catch {
      this.providerBudgetError.set('Failed to remove provider budget.');
    } finally {
      this.providerBudgetLoading.set(false);
    }
  }

  // Send only changed fields. A null budget explicitly removes that limit.
  private limitChanges(section: LimitSection): TeamLimitsPayload | undefined {
    const budget = section === 'team' ? this.teamBudget.value() : this.defaultBudget.value();
    if (budget === undefined) return undefined;
    const changes: TeamLimitsPayload = {};
    if (section === 'team') {
      if (budget !== this.team.team_monthly_budget_micro_cents) changes.team_monthly_budget_micro_cents = budget;
    } else {
      if (budget !== this.team.default_monthly_budget_micro_cents) changes.default_monthly_budget_micro_cents = budget;
      const rates = {
        default_cloud_rpm_limit: this.cloudRpm(),
        default_cloud_tpm_limit: this.cloudTpm(),
        default_local_rpm_limit: this.localRpm(),
        default_local_tpm_limit: this.localTpm(),
      };
      for (const field of Object.keys(rates) as (keyof typeof rates)[]) {
        const value = strToIntOrNull(rates[field]);
        if (value != null && value !== this.team[field]) changes[field] = value;
      }
    }
    return Object.keys(changes).length ? changes : undefined;
  }

  canSaveLimits(section: LimitSection): boolean {
    return this.canEdit && this.saveState[section]() !== 'saving' && !!this.limitChanges(section);
  }

  async saveLimits(section: LimitSection): Promise<void> {
    const state = this.saveState[section];
    if (!this.canEdit || state() === 'saving') return;
    const changes = this.limitChanges(section);
    if (!changes) return;
    state.set('saving');
    try {
      await this.teamService.updateTeamLimits(this.teamId, changes);
      this.settingsSaved.emit(changes);
      state.set('saved');
    } catch {
      state.set('error');
    }
  }

  async confirmDelete(): Promise<void> {
    if (this.deleteLoading()) return;
    this.deleteLoading.set(true);
    this.deleteError.set(false);
    try {
      await this.teamService.deleteTeam(this.teamId);
      this.deleteOpen.set(false);
      this.teamDeleted.emit();
    } catch {
      this.deleteError.set(true);
    } finally {
      this.deleteLoading.set(false);
    }
  }
}
